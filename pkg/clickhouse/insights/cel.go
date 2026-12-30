package insights

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/cel-go/common"
	celast "github.com/google/cel-go/common/ast"
	"github.com/google/cel-go/common/operators"
	celparser "github.com/google/cel-go/parser"
	"github.com/inngest/expr"
	"github.com/inngest/inngest/pkg/expressions"
)

// CELFilter is one compiled ClickHouse SQL WHERE predicate fragment with its
// positional "?" bind arguments. Every compiled filter obeys superset
// semantics: it may match slightly more rows than the exact CEL expression,
// never fewer, so callers can safely push it down to ClickHouse and re-check
// candidates in Go.
type CELFilter struct {
	SQL  string
	Args []any
}

// RenderWhereSQL combines filters with AND into a single ClickHouse WHERE
// predicate fragment and concatenated positional arguments. Returns "", nil,
// nil when no non-empty filters are supplied.
func RenderWhereSQL(filters []CELFilter) (string, []any, error) {
	var parts []string
	var args []any
	for _, f := range filters {
		sql := strings.TrimSpace(f.SQL)
		if sql == "" {
			continue
		}
		if len(filters) > 1 {
			parts = append(parts, "("+sql+")")
		} else {
			parts = append(parts, sql)
		}
		args = append(args, f.Args...)
	}
	if len(parts) == 0 {
		return "", nil, nil
	}
	return strings.Join(parts, " AND "), args, nil
}

// CELEventFilters compiles CEL expressions targeting a run's triggering
// event(s) (event.*) into ClickHouse SQL WHERE predicates over `runs.inputs`
// (`Array(String)` of raw JSON event strings), using `arrayExists(x -> ..., inputs)`.
//
// Top-level conjuncts referencing `output.*` or `error.*` are omitted here and
// handled by CELOutputFilters, so ANDing both filter sets together preserves
// superset semantics for mixed expressions.
func CELEventFilters(ctx context.Context, exprs []string) ([]CELFilter, error) {
	return celExprsToSQL(ctx, exprs, func(root *expr.Node) (*CELFilter, error) {
		var pushable []*expr.Node
		for _, c := range celConjuncts(root) {
			if !celHasOutputLeaf(c) {
				pushable = append(pushable, c)
			}
		}
		pred, err := celNodeToSQL(&expr.Node{Ands: pushable}, runsInputsEventPredicate, isEventPredicateIdent)
		if err != nil || pred == nil {
			return nil, err
		}
		return &CELFilter{
			SQL:  fmt.Sprintf("arrayExists(x -> (%s), inputs)", pred.SQL),
			Args: pred.Args,
		}, nil
	})
}

// CELOutputFilters compiles CEL expressions targeting `runs.output` and
// `runs.error` (as well as any top-level conjuncts mixing `event.*` and
// `output.*`/`error.*`, e.g. `event.name == 'a' || output.ok == true`) into
// ClickHouse SQL WHERE predicates.
func CELOutputFilters(ctx context.Context, exprs []string) ([]CELFilter, error) {
	return celExprsToSQL(ctx, exprs, func(root *expr.Node) (*CELFilter, error) {
		var rest []*expr.Node
		for _, c := range celConjuncts(root) {
			if celHasOutputLeaf(c) {
				rest = append(rest, c)
			}
		}
		return celPostCollapseToSQL(rest)
	})
}

// CELEventTableFilters compiles CEL expressions targeting the `events` table
// directly (`event_id`, `event_name`, `event_v`, `event_ts`, `event_data`).
func CELEventTableFilters(ctx context.Context, exprs []string) ([]CELFilter, error) {
	return celExprsToSQL(ctx, exprs, func(root *expr.Node) (*CELFilter, error) {
		return celNodeToSQL(root, eventsTablePredicate, isEventPredicateIdent)
	})
}

func celExprsToSQL(ctx context.Context, exprs []string, convert func(root *expr.Node) (*CELFilter, error)) ([]CELFilter, error) {
	filters := []CELFilter{}
	p := expressions.ParserSingleton()

	for _, celExpr := range exprs {
		tree, err := p.Parse(ctx, expr.StringExpression(celExpr))
		if err != nil {
			return nil, fmt.Errorf("insights: parsing CEL expression %q: %w", celExpr, err)
		}
		if tree.HasMacros {
			return nil, fmt.Errorf("insights: macros are not supported in CEL expression %q", celExpr)
		}
		// Leave negated boolean logic (!(a && b)) and composite literals
		// ([1, 2], {...}) unconstrained so Go post-filtering handles them
		// faithfully without risking false negatives.
		if celNegatesLogic(celExpr) || celHasCompositeLiteral(celExpr) {
			continue
		}

		f, err := convert(&tree.Root)
		if err != nil {
			return nil, err
		}
		if f != nil && f.SQL != "" {
			filters = append(filters, *f)
		}
	}
	return filters, nil
}

// celNegatesLogic reports whether celExpr applies `!` over `&&` or `||`.
func celNegatesLogic(celExpr string) bool {
	parsed, errs := celparser.Parse(common.NewTextSource(celExpr))
	if errs != nil && len(errs.GetErrors()) > 0 {
		return true
	}
	var walk func(e celast.Expr, negated bool) bool
	walk = func(e celast.Expr, negated bool) bool {
		switch e.Kind() {
		case celast.CallKind:
			call := e.AsCall()
			switch call.FunctionName() {
			case operators.LogicalNot:
				negated = true
			case operators.LogicalAnd, operators.LogicalOr:
				if negated {
					return true
				}
			}
			if call.IsMemberFunction() && walk(call.Target(), negated) {
				return true
			}
			for _, arg := range call.Args() {
				if walk(arg, negated) {
					return true
				}
			}
		case celast.SelectKind:
			return walk(e.AsSelect().Operand(), negated)
		}
		return false
	}
	return walk(parsed.Expr(), false)
}

// celHasCompositeLiteral reports whether celExpr contains a list, map, or
// struct literal.
func celHasCompositeLiteral(celExpr string) bool {
	parsed, errs := celparser.Parse(common.NewTextSource(celExpr))
	if errs != nil && len(errs.GetErrors()) > 0 {
		return true
	}
	var walk func(e celast.Expr) bool
	walk = func(e celast.Expr) bool {
		switch e.Kind() {
		case celast.ListKind, celast.MapKind, celast.StructKind:
			return true
		case celast.CallKind:
			call := e.AsCall()
			if call.IsMemberFunction() && walk(call.Target()) {
				return true
			}
			for _, arg := range call.Args() {
				if walk(arg) {
					return true
				}
			}
		case celast.SelectKind:
			return walk(e.AsSelect().Operand())
		}
		return false
	}
	return walk(parsed.Expr())
}

type celLeafConverter func(ident string, literal any, op string) (*CELFilter, error)

func celNodeToSQL(n *expr.Node, leaf celLeafConverter, include func(ident string) bool) (*CELFilter, error) {
	var conj []CELFilter

	if n.HasPredicate() && n.Predicate.LiteralIdent == nil && include(n.Predicate.Ident) {
		f, err := leaf(n.Predicate.Ident, n.Predicate.Literal, n.Predicate.Operator)
		if err != nil {
			return nil, err
		}
		if f != nil && f.SQL != "" {
			conj = append(conj, *f)
		}
	}

	for _, c := range n.Ands {
		f, err := celNodeToSQL(c, leaf, include)
		if err != nil {
			return nil, err
		}
		if f != nil && f.SQL != "" {
			conj = append(conj, *f)
		}
	}

	if len(n.Ors) > 0 {
		f, err := celOrToSQL(n.Ors, func(c *expr.Node) (*CELFilter, error) {
			return celNodeToSQL(c, leaf, include)
		})
		if err != nil {
			return nil, err
		}
		if f != nil && f.SQL != "" {
			conj = append(conj, *f)
		}
	}

	return celAndFilters(conj), nil
}

// celOrToSQL ORs branch filters; if ANY branch is unconstrained (nil), the
// entire OR becomes unconstrained so we never narrow the superset.
func celOrToSQL(nodes []*expr.Node, convert func(*expr.Node) (*CELFilter, error)) (*CELFilter, error) {
	disj := make([]CELFilter, 0, len(nodes))
	unconstrained := false
	for _, c := range nodes {
		f, err := convert(c)
		if err != nil {
			return nil, err
		}
		if f == nil || f.SQL == "" {
			unconstrained = true
			continue
		}
		disj = append(disj, *f)
	}
	if unconstrained || len(disj) == 0 {
		return nil, nil
	}
	if len(disj) == 1 {
		return &disj[0], nil
	}
	parts := make([]string, len(disj))
	var args []any
	for i, d := range disj {
		parts[i] = "(" + d.SQL + ")"
		args = append(args, d.Args...)
	}
	return &CELFilter{
		SQL:  "(" + strings.Join(parts, " OR ") + ")",
		Args: args,
	}, nil
}

func celAndFilters(conj []CELFilter) *CELFilter {
	switch len(conj) {
	case 0:
		return nil
	case 1:
		return &conj[0]
	default:
		parts := make([]string, len(conj))
		var args []any
		for i, c := range conj {
			parts[i] = "(" + c.SQL + ")"
			args = append(args, c.Args...)
		}
		return &CELFilter{
			SQL:  "(" + strings.Join(parts, " AND ") + ")",
			Args: args,
		}
	}
}

func celConjuncts(n *expr.Node) []*expr.Node {
	var out []*expr.Node
	if n.HasPredicate() {
		out = append(out, &expr.Node{Predicate: n.Predicate})
	}
	for _, c := range n.Ands {
		out = append(out, celConjuncts(c)...)
	}
	if len(n.Ors) > 0 {
		out = append(out, &expr.Node{Ors: n.Ors})
	}
	return out
}

func celHasOutputLeaf(n *expr.Node) bool {
	if n.HasPredicate() && isOutputPredicateIdent(n.Predicate.Ident) {
		return true
	}
	for _, c := range n.Ands {
		if celHasOutputLeaf(c) {
			return true
		}
	}
	for _, c := range n.Ors {
		if celHasOutputLeaf(c) {
			return true
		}
	}
	return false
}

func celPostCollapseToSQL(conjuncts []*expr.Node) (*CELFilter, error) {
	var (
		conj      []CELFilter
		eventOnly []*expr.Node
	)
	for _, c := range conjuncts {
		if !celHasOutputLeaf(c) {
			eventOnly = append(eventOnly, c)
			continue
		}
		var (
			f   *CELFilter
			err error
		)
		if c.HasPredicate() {
			f, err = celNodeToSQL(c, runsOutputPredicate, isOutputPredicateIdent)
		} else {
			f, err = celOrToSQL(c.Ors, func(n *expr.Node) (*CELFilter, error) {
				return celPostCollapseToSQL(celConjuncts(n))
			})
		}
		if err != nil {
			return nil, err
		}
		if f != nil && f.SQL != "" {
			conj = append(conj, *f)
		}
	}

	if len(eventOnly) > 0 {
		ev, err := celNodeToSQL(&expr.Node{Ands: eventOnly}, runsInputsEventPredicate, isEventPredicateIdent)
		if err != nil {
			return nil, err
		}
		if ev != nil && ev.SQL != "" {
			conj = append(conj, CELFilter{
				SQL:  fmt.Sprintf("arrayExists(x -> (%s), inputs)", ev.SQL),
				Args: ev.Args,
			})
		}
	}

	return celAndFilters(conj), nil
}

func isEventPredicateIdent(ident string) bool {
	return strings.HasPrefix(ident, "event.")
}

func isOutputPredicateIdent(ident string) bool {
	return ident == "output" || ident == "error" ||
		strings.HasPrefix(ident, "output.") || strings.HasPrefix(ident, "output[") ||
		strings.HasPrefix(ident, "error.") || strings.HasPrefix(ident, "error[")
}

// --- Field predicate converters ---

func eventsTablePredicate(ident string, literal any, op string) (*CELFilter, error) {
	switch ident {
	case "event.id":
		return celStringColumnOp("event_id", nil, literal, op), nil
	case "event.name":
		return celStringColumnOp("event_name", nil, literal, op), nil
	case "event.v":
		return celVersionColumnOp("event_v", nil, literal, op), nil
	case "event.ts":
		return celNumericColumnOp("event_ts", nil, literal, op), nil
	case "event.data":
		// event.data is always a map in Go, so == null / != null are left unconstrained.
		if literal == nil {
			return nil, nil
		}
		return handleClickHouseJSONFilter("event_data", "", literal, op, false), nil
	}
	if suffix, ok := trimCELPrefix(ident, "event.data"); ok {
		return handleClickHouseJSONFilter("event_data", suffix, literal, op, false), nil
	}
	return nil, nil
}

func runsInputsEventPredicate(ident string, literal any, op string) (*CELFilter, error) {
	const doc = "x"
	switch ident {
	case "event.id":
		return celStringColumnOp("JSONExtractString("+doc+", ?)", []any{"id"}, literal, op), nil
	case "event.name":
		return celStringColumnOp("JSONExtractString("+doc+", ?)", []any{"name"}, literal, op), nil
	case "event.v":
		return celVersionColumnOp("JSONExtractString("+doc+", ?)", []any{"v"}, literal, op), nil
	case "event.ts":
		if num, ok := celFloatLiteral(literal); ok {
			return celNumericColumnOp("JSONExtractFloat("+doc+", ?)", []any{"ts"}, num, op), nil
		}
		return nil, nil
	case "event.data":
		if literal == nil {
			return nil, nil
		}
		return handleClickHouseJSONFilter(doc, "data", literal, op, false), nil
	}
	if suffix, ok := trimCELPrefix(ident, "event.data"); ok {
		if strings.HasPrefix(suffix, "[") {
			return handleClickHouseJSONFilter(doc, "data"+suffix, literal, op, false), nil
		}
		return handleClickHouseJSONFilter(doc, "data."+suffix, literal, op, false), nil
	}
	return nil, nil
}

func runsOutputPredicate(ident string, literal any, op string) (*CELFilter, error) {
	const (
		outputDoc = "coalesce(output, '')"
		errorDoc  = "coalesce(error, '')"
	)
	if ident == "output" {
		return handleClickHouseJSONFilter(outputDoc, "", literal, op, false), nil
	}
	if suffix, ok := trimCELPrefix(ident, "output"); ok {
		return handleClickHouseJSONFilter(outputDoc, suffix, literal, op, false), nil
	}
	if ident == "error" {
		return handleClickHouseJSONFilter(errorDoc, "", literal, op, false), nil
	}
	if suffix, ok := trimCELPrefix(ident, "error"); ok {
		return handleClickHouseJSONFilter(errorDoc, suffix, literal, op, false), nil
	}
	return nil, nil
}

func trimCELPrefix(ident, prefix string) (string, bool) {
	if strings.HasPrefix(ident, prefix+".") {
		return strings.TrimPrefix(ident, prefix+"."), true
	}
	if strings.HasPrefix(ident, prefix+"[") {
		return strings.TrimPrefix(ident, prefix), true
	}
	return "", false
}

func celStringColumnOp(colExpr string, colArgs []any, literal any, op string) *CELFilter {
	v, ok := literal.(string)
	if !ok {
		return nil
	}
	switch op {
	case operators.Equals:
		return &CELFilter{
			SQL:  colExpr + " = ?",
			Args: append(append([]any{}, colArgs...), v),
		}
	case operators.NotEquals:
		return &CELFilter{
			SQL:  colExpr + " != ?",
			Args: append(append([]any{}, colArgs...), v),
		}
	}
	return nil
}

func celVersionColumnOp(colExpr string, colArgs []any, literal any, op string) *CELFilter {
	switch lit := literal.(type) {
	case nil:
		switch op {
		case operators.Equals:
			return &CELFilter{
				SQL:  colExpr + " = ''",
				Args: append([]any{}, colArgs...),
			}
		case operators.NotEquals:
			return &CELFilter{
				SQL:  colExpr + " != ''",
				Args: append([]any{}, colArgs...),
			}
		}
	case string:
		switch op {
		case operators.Equals:
			return &CELFilter{
				SQL:  colExpr + " = ?",
				Args: append(append([]any{}, colArgs...), lit),
			}
		case operators.NotEquals:
			// Unversioned events (stored as '') match `event.v != "x"` in Go.
			args := make([]any, 0, len(colArgs)*2+1)
			args = append(args, colArgs...)
			args = append(args, colArgs...)
			args = append(args, lit)
			return &CELFilter{
				SQL:  fmt.Sprintf("(%s = '' OR %s != ?)", colExpr, colExpr),
				Args: args,
			}
		}
	}
	return nil
}

func celNumericColumnOp(colExpr string, colArgs []any, literal any, op string) *CELFilter {
	switch literal.(type) {
	case int64, float64:
	default:
		return nil
	}
	sqlOp, ok := celSQLComparisonOp(op)
	if !ok {
		return nil
	}
	return &CELFilter{
		SQL:  fmt.Sprintf("%s %s ?", colExpr, sqlOp),
		Args: append(append([]any{}, colArgs...), literal),
	}
}

func celSQLComparisonOp(op string) (string, bool) {
	switch op {
	case operators.Equals:
		return "=", true
	case operators.NotEquals:
		return "!=", true
	case operators.Greater:
		return ">", true
	case operators.GreaterEquals:
		return ">=", true
	case operators.Less:
		return "<", true
	case operators.LessEquals:
		return "<=", true
	default:
		return "", false
	}
}

// handleClickHouseJSONFilter compiles a CEL JSON leaf predicate using
// ClickHouse's JSONExtractString, JSONExtractFloat, JSONExtractBool, JSONHas,
// and JSONType functions with strict superset semantics.
//
// When matchEscapedDots is true (for ClickHouse JSON / Dynamic columns whose
// keys were encoded with '.' -> '%2E'), any path segment containing '.' is
// matched against both the raw key and the '%2E'-escaped key with OR so the
// prefilter produces zero false negatives whether ClickHouse serializes with
// json_type_escape_dots_in_keys=0 or json_type_escape_dots_in_keys=1.
func handleClickHouseJSONFilter(docExpr, fieldPath string, literal any, op string, matchEscapedDots bool) *CELFilter {
	// Inequality (!=) on a JSON path is left unconstrained:
	// - Non-null != (e.g. `a != "1"`) holds in CEL for `{"a": 1}` and for a
	//   missing `a`, which a typed JSONExtract != would falsely drop.
	// - `!= null` holds in CEL for an empty object `{}`, which ClickHouse's
	//   JSON type drops during ingestion (causing JSONHas to return 0).
	if op == operators.NotEquals {
		return nil
	}

	pathArgs, ok := parseCELFieldPath(fieldPath)
	if !ok {
		return nil
	}
	rawFilter := buildClickHouseJSONFilter(docExpr, pathArgs, literal, op)
	if rawFilter == nil {
		return nil
	}

	if matchEscapedDots {
		if escapedArgs, hasDots := escapeDottedPathArgs(pathArgs); hasDots {
			escFilter := buildClickHouseJSONFilter(docExpr, escapedArgs, literal, op)
			if escFilter != nil {
				args := make([]any, 0, len(rawFilter.Args)+len(escFilter.Args))
				args = append(args, rawFilter.Args...)
				args = append(args, escFilter.Args...)
				return &CELFilter{
					SQL:  fmt.Sprintf("((%s) OR (%s))", rawFilter.SQL, escFilter.SQL),
					Args: args,
				}
			}
		}
	}

	return rawFilter
}

func escapeDottedPathArgs(pathArgs []any) ([]any, bool) {
	hasDots := false
	for _, a := range pathArgs {
		if s, ok := a.(string); ok && strings.Contains(s, ".") {
			hasDots = true
			break
		}
	}
	if !hasDots {
		return nil, false
	}
	out := make([]any, len(pathArgs))
	for i, a := range pathArgs {
		if s, ok := a.(string); ok {
			out[i] = strings.ReplaceAll(s, ".", "%2E")
		} else {
			out[i] = a
		}
	}
	return out, true
}

func buildClickHouseJSONFilter(docExpr string, pathArgs []any, literal any, op string) *CELFilter {
	callArgs := buildJSONCallArgs(docExpr, len(pathArgs))

	switch v := literal.(type) {
	case string:
		if op != operators.Equals {
			return nil
		}
		args := make([]any, 0, len(pathArgs)+1)
		args = append(args, pathArgs...)
		args = append(args, v)
		return &CELFilter{
			SQL:  fmt.Sprintf("JSONExtractString(%s) = ?", callArgs),
			Args: args,
		}

	case int64, float64:
		// JSONExtractFloat yields Float64 and Go JSON decoding + cel-go compare
		// numbers as float64. Binding an int64 directly would make ClickHouse
		// perform exact Float64-vs-Int64 comparison and drop rows for integers
		// above 2^53.
		num, _ := celFloatLiteral(v)
		sqlOp, ok := celSQLComparisonOp(op)
		if !ok || op == operators.NotEquals {
			return nil
		}
		switch op {
		case operators.Less, operators.LessEquals:
			// pkg/expressions orders missing keys below every number (even
			// negative ones), whereas JSONExtractFloat returns 0 for missing
			// keys. Including `NOT JSONHas(...)` (or `JSONType(...) = 'Null'`
			// for root paths) preserves superset semantics.
			args := make([]any, 0, len(pathArgs)*2+1)
			args = append(args, pathArgs...)
			args = append(args, num)
			args = append(args, pathArgs...)
			if len(pathArgs) > 0 {
				return &CELFilter{
					SQL:  fmt.Sprintf("(JSONExtractFloat(%s) %s ? OR NOT JSONHas(%s))", callArgs, sqlOp, callArgs),
					Args: args,
				}
			}
			return &CELFilter{
				SQL:  fmt.Sprintf("(JSONExtractFloat(%s) %s ? OR JSONType(%s) = 'Null')", callArgs, sqlOp, callArgs),
				Args: args,
			}
		default:
			args := make([]any, 0, len(pathArgs)+1)
			args = append(args, pathArgs...)
			args = append(args, num)
			return &CELFilter{
				SQL:  fmt.Sprintf("JSONExtractFloat(%s) %s ?", callArgs, sqlOp),
				Args: args,
			}
		}

	case bool:
		if op != operators.Equals {
			return nil
		}
		args := make([]any, 0, len(pathArgs)+1)
		args = append(args, pathArgs...)
		args = append(args, v)
		return &CELFilter{
			SQL:  fmt.Sprintf("JSONExtractBool(%s) = ?", callArgs),
			Args: args,
		}

	case nil:
		if op == operators.Equals {
			// JSONType returns 'Null' for both explicit JSON null and missing keys.
			return &CELFilter{
				SQL:  fmt.Sprintf("JSONType(%s) = 'Null'", callArgs),
				Args: append([]any{}, pathArgs...),
			}
		}
	}

	return nil
}

func buildJSONCallArgs(docExpr string, numPathArgs int) string {
	if numPathArgs == 0 {
		return docExpr
	}
	var b strings.Builder
	b.WriteString(docExpr)
	for range numPathArgs {
		b.WriteString(", ?")
	}
	return b.String()
}

func celFloatLiteral(v any) (float64, bool) {
	switch n := v.(type) {
	case int64:
		return float64(n), true
	case float64:
		return n, true
	default:
		return 0, false
	}
}

// parseCELFieldPath splits a CEL field path rendered by pkg/expr (e.g.
// `user.items[0].name` or `foo["a.b"]`) into ClickHouse JSONExtract* variadic
// key arguments: object keys as string, and non-negative integer array indices
// converted from 0-based CEL indexing to 1-based ClickHouse JSONExtract
// indexing. Returns ok=false if a bracket key contains an escape sequence that
// cannot be safely unescaped, signaling callers to skip SQL pushdown.
func parseCELFieldPath(fieldPath string) ([]any, bool) {
	if fieldPath == "" {
		return nil, true
	}
	var out []any
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	for i := 0; i < len(fieldPath); i++ {
		switch c := fieldPath[i]; c {
		case '.':
			flush()
		case '[':
			flush()
			rest := fieldPath[i+1:]
			end := findClosingCELBracket(rest)
			var key string
			if end >= 0 {
				key = rest[:end]
				i += end + 1
			} else {
				key = rest
				i = len(fieldPath)
			}
			// Strip optional quotes around bracket string keys (e.g. ["a.b"]).
			if len(key) >= 2 && ((key[0] == '"' && key[len(key)-1] == '"') || (key[0] == '\'' && key[len(key)-1] == '\'')) {
				unescaped, ok := unescapeCELQuotedKey(key[1:len(key)-1], key[0])
				if !ok {
					return nil, false
				}
				out = append(out, unescaped)
				continue
			}
			if idx, err := strconv.Atoi(key); err == nil && idx >= 0 {
				// ClickHouse JSONExtract* array indices are 1-based.
				out = append(out, idx+1)
			} else {
				out = append(out, key)
			}
		default:
			cur.WriteByte(c)
		}
	}
	flush()
	return out, true
}

func unescapeCELQuotedKey(inner string, quote byte) (string, bool) {
	if !strings.ContainsRune(inner, '\\') {
		return inner, true
	}
	var b strings.Builder
	b.Grow(len(inner))
	for i := 0; i < len(inner); i++ {
		if inner[i] != '\\' {
			b.WriteByte(inner[i])
			continue
		}
		if i+1 >= len(inner) {
			return "", false
		}
		i++
		switch inner[i] {
		case '\\':
			b.WriteByte('\\')
		case quote:
			b.WriteByte(quote)
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		default:
			// Unknown escape (e.g. \x.., \u....): bail out of SQL pushdown so
			// Go CEL evaluation handles the exact key semantics.
			return "", false
		}
	}
	return b.String(), true
}

func findClosingCELBracket(s string) int {
	var quote byte
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if quote != 0 {
			if ch == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if ch == quote {
				quote = 0
			}
			continue
		}
		if ch == '"' || ch == '\'' {
			quote = ch
			continue
		}
		if ch == ']' {
			return i
		}
	}
	return -1
}
