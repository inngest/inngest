package insights

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// pathsEqual reports whether two PathSegment slices are identical.
func pathsEqual(a, b []PathSegment) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// lookupPathIn returns the hint declared for exactly path among pathHints,
// or HintNone if none matches.
func lookupPathIn(pathHints []PathHint, path []PathSegment) ColumnHint {
	for _, ph := range pathHints {
		if pathsEqual(ph.Path, path) {
			return ph.Hint
		}
	}
	return HintNone
}

// projectPathHints returns pathHints entries whose Path begins with prefix,
// stripping prefix from each matching entry.
func projectPathHints(pathHints []PathHint, prefix []PathSegment) []PathHint {
	if len(pathHints) == 0 {
		return nil
	}
	if len(prefix) == 0 {
		return pathHints
	}
	var projected []PathHint
	for _, ph := range pathHints {
		if len(ph.Path) < len(prefix) || !pathsEqual(ph.Path[:len(prefix)], prefix) {
			continue
		}
		rest := ph.Path[len(prefix):]
		if len(rest) == 0 {
			rest = nil
		}
		projected = append(projected, PathHint{Path: rest, Hint: ph.Hint})
	}
	return projected
}

// projectJSONSubPathHints projects baseHints through path; when collects is
// true (a JSONPath `[*]` wildcard), any resulting root entry also emits a
// `{wc}` sibling so both root UI inspection and downstream unnesting work.
func projectJSONSubPathHints(baseHints []PathHint, path []PathSegment, collects bool) []PathHint {
	projected := projectPathHints(baseHints, path)
	if !collects || len(projected) == 0 {
		return projected
	}
	out := make([]PathHint, len(projected), len(projected)+1)
	copy(out, projected)
	for _, ph := range projected {
		if len(ph.Path) == 0 {
			out = append(out, PathHint{Path: []PathSegment{wc}, Hint: ph.Hint})
		}
	}
	return out
}

// wrapArrayElementPathHints prepends an array-wildcard segment (`wc`) to every
// entry in ph, describing the result of array-wrapping aggregates such as
// `groupArray(x)` and `groupUniqArray(x)`.
func wrapArrayElementPathHints(ph []PathHint) []PathHint {
	if len(ph) == 0 {
		return nil
	}
	wrapped := make([]PathHint, len(ph))
	for i, p := range ph {
		path := make([]PathSegment, 0, len(p.Path)+1)
		path = append(path, wc)
		path = append(path, p.Path...)
		wrapped[i] = PathHint{Path: path, Hint: p.Hint}
	}
	return wrapped
}

// parseJSONPath tokenizes a SQL/ClickHouse JSONPath expression (with optional
// leading "$") into []PathSegment, matching DuckDB's pathhint.go semantics:
// `.key` / `["key"]` -> seg(key), `[*]` -> wc (collects=true), `[0]` -> wc.
func parseJSONPath(raw string) (segs []PathSegment, collects bool) {
	p := raw
	if !strings.HasPrefix(p, "$") {
		if p == "" {
			return nil, false
		}
		return []PathSegment{seg(p)}, false
	}
	p = strings.TrimPrefix(p, "$")
	for len(p) > 0 {
		switch {
		case strings.HasPrefix(p, "[*]"):
			segs = append(segs, wc)
			collects = true
			p = p[3:]
		case p[0] == '[':
			closeIdx := strings.IndexByte(p, ']')
			if closeIdx < 0 {
				return append(segs, seg(p)), collects
			}
			inner := strings.TrimSpace(p[1:closeIdx])
			p = p[closeIdx+1:]
			if len(inner) >= 2 && ((inner[0] == '"' && inner[len(inner)-1] == '"') || (inner[0] == '\'' && inner[len(inner)-1] == '\'')) {
				segs = append(segs, seg(inner[1:len(inner)-1]))
			} else if _, err := strconv.Atoi(inner); err == nil {
				segs = append(segs, wc)
			} else {
				segs = append(segs, seg("["+inner+"]"))
			}
		case p[0] == '.':
			p = p[1:]
			if len(p) == 0 {
				break
			}
			if p[0] == '"' {
				endQ := strings.IndexByte(p[1:], '"')
				if endQ >= 0 {
					segs = append(segs, seg(p[1:1+endQ]))
					p = p[2+endQ:]
					continue
				}
			}
			end := strings.IndexAny(p, ".[")
			if end < 0 {
				segs = append(segs, seg(p))
				p = ""
			} else {
				segs = append(segs, seg(p[:end]))
				p = p[end:]
			}
		default:
			end := strings.IndexAny(p, ".[")
			if end < 0 {
				segs = append(segs, seg(p))
				p = ""
			} else {
				segs = append(segs, seg(p[:end]))
				p = p[end:]
			}
		}
	}
	return segs, collects
}

// hintScope tracks the in-scope tables (logical, CTE, subquery) and ARRAY JOIN
// column overlays for a single SELECT branch.
type hintScope struct {
	tables            map[string]logicalTable
	order             []logicalTable
	arrayJoinCols     map[string][]PathHint
	arrayJoinDecoders map[string]jsonDecodeKind
}

func (s *hintScope) lookupBareColumn(name string) ([]PathHint, bool) {
	lower := strings.ToLower(name)
	if s.arrayJoinCols != nil {
		if ph, ok := s.arrayJoinCols[lower]; ok {
			return ph, true
		}
	}
	for _, tbl := range s.order {
		if col, ok := tbl.column(name); ok {
			return col.pathHints, true
		}
	}
	return nil, false
}

func (s *hintScope) lookupTableColumn(tblAlias, colName string) ([]PathHint, bool) {
	if tbl, ok := s.tables[strings.ToLower(tblAlias)]; ok {
		if col, ok := tbl.column(colName); ok {
			return col.pathHints, true
		}
	}
	return nil, false
}

const maxDerivedColumns = 1024

// deriveSelectTable resolves the projected column names and PathHints for a
// SELECT list `[start, end)`, returning a synthetic logicalTable usable both
// for outer ColumnPathHints and as a CTE/subquery table in enclosing scopes.
func (t *transpiler) deriveSelectTable(start, end int, scope *hintScope, trackOuterWildcard bool) logicalTable {
	derived := logicalTable{
		columns: make(map[string]knownColumn),
	}

	// Skip leading DISTINCT / ALL / DISTINCT ON (...)
	i := start
	if i < end && (t.tokens[i].isKeyword("DISTINCT") || t.tokens[i].isKeyword("ALL")) {
		i++
		if i < end && t.tokens[i].isKeyword("ON") && i+1 < end && t.tokens[i+1].Kind == tokLParen {
			i = t.matchParen[i+1] + 1
		}
	}

	items := t.splitTopLevelCommas(i, end)
	if len(items) == 0 {
		return derived
	}

	exceeded := false
	addCol := func(name string, ph []PathHint, ct ColumnType, dec jsonDecodeKind) {
		if len(derived.columnOrder) >= maxDerivedColumns {
			exceeded = true
			return
		}
		colName := name
		if colName == "" {
			colName = "__col_" + strconv.Itoa(len(derived.columnOrder))
		}
		kc := knownColumn{colType: ct, pathHints: ph, jsonDecode: dec}
		derived.columnOrder = append(derived.columnOrder, colName)
		derived.orderedColumns = append(derived.orderedColumns, kc)
		// Preserve exact alias case so ClickHouse case-distinct aliases such as
		// `payload` and `Payload` do not overwrite each other. Keep the first
		// entry if the exact same alias repeats (positional consumers read
		// orderedColumns directly).
		if _, exists := derived.columns[colName]; !exists {
			derived.columns[colName] = kc
		}
	}

	// Fast-path lone bare `*` or `tbl.*` (with no column transformers and no
	// ARRAY JOIN column overrides) so outerWildcardTable is preserved for
	// Execute's column-hint matching.
	if trackOuterWildcard && len(items) == 1 && len(scope.arrayJoinCols) == 0 && len(scope.arrayJoinDecoders) == 0 {
		s, e := items[0][0], items[0][1]
		if e-s == 1 && t.tokens[s].Raw == "*" && len(scope.order) == 1 && scope.order[0].name != "" {
			t.outerWildcardTable = scope.order[0].name
		} else if e-s == 3 && t.tokens[s+1].Kind == tokDot && t.tokens[s+2].Raw == "*" {
			if tbl, ok := scope.tables[strings.ToLower(t.tokens[s].Value)]; ok && tbl.name != "" {
				t.outerWildcardTable = tbl.name
			}
		}
	}

	for _, it := range items {
		if exceeded {
			return logicalTable{}
		}
		s, e := it[0], it[1]
		if s >= e {
			continue
		}

		// Handle `*` and `t.*` with optional EXCEPT / REPLACE / APPLY column transformers.
		if cols, handled, ok := t.expandStarItem(s, e, scope); handled {
			if !ok || len(derived.columnOrder)+len(cols) > maxDerivedColumns {
				return logicalTable{}
			}
			for _, c := range cols {
				addCol(c.name, c.ph, c.colType, c.jsonDecode)
			}
			continue
		}

		// Handle ClickHouse `COLUMNS(...)` with optional EXCEPT / REPLACE / APPLY transformers.
		if cols, handled, ok := t.expandColumnsItem(s, e, scope); handled {
			if !ok || len(derived.columnOrder)+len(cols) > maxDerivedColumns {
				return logicalTable{}
			}
			for _, c := range cols {
				addCol(c.name, c.ph, c.colType, c.jsonDecode)
			}
			continue
		}

		// If COLUMNS(...) or untuple(...) appears nested inside a larger
		// projection expression, ClickHouse can still expand it into multiple
		// output columns whose width we don't know statically; bail out
		// conservatively rather than misaligning subsequent positions.
		if t.containsDynamicExpansion(s, e) {
			return logicalTable{}
		}

		exprEnd, alias := stripSelectAliasWithName(t.tokens, s, e)
		ph := t.resolveExprPathHints(s, exprEnd, scope)
		ct := t.resolveExprColumnType(s, exprEnd, scope)
		dec := t.resolveExprJSONDecode(s, exprEnd, scope)
		colName := alias
		if colName == "" {
			colName = inferSelectItemName(t.tokens, s, exprEnd)
		}
		addCol(colName, ph, ct, dec)
	}
	if exceeded {
		return logicalTable{}
	}

	return derived
}

type expandedHintCol struct {
	name       string
	ph         []PathHint
	colType    ColumnType
	jsonDecode jsonDecodeKind
}

func scopeTableExpandedCols(tables []logicalTable, scope *hintScope) ([]expandedHintCol, bool) {
	if len(tables) == 0 {
		return nil, false
	}
	var cols []expandedHintCol
	for _, tbl := range tables {
		if len(tbl.columnOrder) == 0 {
			// Opaque subquery/CTE whose projected columns could not be derived;
			// width cannot be known statically.
			return nil, false
		}
		if len(cols)+len(tbl.columnOrder) > maxDerivedColumns {
			return nil, false
		}
		for idx, colName := range tbl.columnOrder {
			kc := tbl.columnAt(idx)
			ph := kc.pathHints
			ct := kc.colType
			dec := kc.jsonDecode
			lower := strings.ToLower(colName)
			if scope.arrayJoinCols != nil {
				if override, ok := scope.arrayJoinCols[lower]; ok {
					ph = override
				}
			}
			if scope.arrayJoinDecoders != nil {
				if override, ok := scope.arrayJoinDecoders[lower]; ok {
					dec = override
					if dec == jsonDecodeValue {
						ct = ColumnTypeJSON
					}
				}
			}
			cols = append(cols, expandedHintCol{name: colName, ph: ph, colType: ct, jsonDecode: dec})
		}
	}
	return cols, true
}

// expandStarItem expands `*` or `t.*` (including ClickHouse `EXCEPT (...)`,
// `REPLACE (expr AS col)`, and `APPLY (...)` transformers) into positionally
// aligned columns. Returns (cols, handled, ok) where ok=false means the width
// could not be determined statically.
func (t *transpiler) expandStarItem(start, end int, scope *hintScope) ([]expandedHintCol, bool, bool) {
	var (
		tables   []logicalTable
		afterIdx int
	)

	switch {
	case t.tokens[start].Raw == "*":
		tables = scope.order
		afterIdx = start + 1
	case start+2 < end && (t.tokens[start].Kind == tokIdent || t.tokens[start].Kind == tokQuotedIdent) &&
		t.tokens[start+1].Kind == tokDot && t.tokens[start+2].Raw == "*":
		tbl, ok := scope.tables[strings.ToLower(t.tokens[start].Value)]
		if !ok {
			return nil, true, false
		}
		tables = []logicalTable{tbl}
		afterIdx = start + 3
	default:
		return nil, false, false
	}

	cols, ok := scopeTableExpandedCols(tables, scope)
	if !ok {
		return nil, true, false
	}
	return t.applyColumnTransformers(cols, afterIdx, end, scope), true, true
}

// expandColumnsItem expands ClickHouse `COLUMNS('regex')` or `COLUMNS(a, b)`
// (with optional trailing EXCEPT / REPLACE / APPLY transformers) against the
// known in-scope columns so subsequent SELECT items keep accurate positional
// types, hints, and JSON decoders.
func (t *transpiler) expandColumnsItem(start, end int, scope *hintScope) ([]expandedHintCol, bool, bool) {
	if start+1 >= end || t.tokens[start].Kind != tokIdent || t.tokens[start].upper() != "COLUMNS" || t.tokens[start+1].Kind != tokLParen {
		return nil, false, false
	}
	closeIdx := t.matchParen[start+1]
	argStart, argEnd := start+2, closeIdx
	if argStart >= argEnd {
		return nil, true, false
	}

	allCols, ok := scopeTableExpandedCols(scope.order, scope)
	if !ok {
		return nil, true, false
	}

	var matched []expandedHintCol
	if argEnd-argStart == 1 && t.tokens[argStart].Kind == tokString {
		pattern := unquoteSQLString(t.tokens[argStart].Value)
		re, err := regexp.Compile(pattern)
		if err != nil {
			return nil, true, false
		}
		for _, c := range allCols {
			if re.MatchString(c.name) {
				matched = append(matched, c)
			}
		}
	} else {
		items := t.splitTopLevelCommas(argStart, argEnd)
		for _, it := range items {
			if it[1]-it[0] != 1 {
				return nil, true, false
			}
			want := t.tokens[it[0]].Value
			found := false
			for _, c := range allCols {
				if c.name == want || strings.EqualFold(c.name, want) {
					matched = append(matched, c)
					found = true
					break
				}
			}
			if !found {
				return nil, true, false
			}
		}
	}

	return t.applyColumnTransformers(matched, closeIdx+1, end, scope), true, true
}

func (t *transpiler) containsDynamicExpansion(start, end int) bool {
	for i := start; i < end; i++ {
		if (t.tokens[i].Kind == tokIdent || t.tokens[i].Kind == tokQuotedIdent) &&
			i+1 < end && t.tokens[i+1].Kind == tokLParen {
			upper := t.tokens[i].upper()
			if upper == "COLUMNS" || upper == "UNTUPLE" {
				return true
			}
		}
	}
	return false
}

func (t *transpiler) applyColumnTransformers(cols []expandedHintCol, afterIdx, end int, scope *hintScope) []expandedHintCol {
	// Apply trailing EXCEPT / REPLACE / APPLY column transformers.
	k := afterIdx
	for k < end && t.tokens[k].Kind == tokIdent {
		switch t.tokens[k].upper() {
		case "EXCEPT":
			k++
			if k < end && t.tokens[k].isKeyword("STRICT") {
				k++
			}
			excluded := make(map[string]bool)
			if k < end && t.tokens[k].Kind == tokLParen {
				closeIdx := t.matchParen[k]
				for _, item := range t.splitTopLevelCommas(k+1, closeIdx) {
					if item[0] < item[1] {
						excluded[strings.ToLower(t.tokens[item[0]].Value)] = true
					}
				}
				k = closeIdx + 1
			} else if k < end {
				excluded[strings.ToLower(t.tokens[k].Value)] = true
				k++
			}
			filtered := cols[:0]
			for _, c := range cols {
				if !excluded[strings.ToLower(c.name)] {
					filtered = append(filtered, c)
				}
			}
			cols = filtered

		case "REPLACE":
			k++
			if k < end && t.tokens[k].isKeyword("STRICT") {
				k++
			}
			if k >= end || t.tokens[k].Kind != tokLParen {
				return cols
			}
			closeIdx := t.matchParen[k]
			for _, item := range t.splitTopLevelCommas(k+1, closeIdx) {
				asIdx := t.findLastTopLevelKeyword(item[0], item[1], "AS")
				if asIdx > item[0] && asIdx+1 < item[1] {
					targetName := strings.ToLower(t.tokens[asIdx+1].Value)
					repPH := t.resolveExprPathHints(item[0], asIdx, scope)
					repCT := t.resolveExprColumnType(item[0], asIdx, scope)
					repDec := t.resolveExprJSONDecode(item[0], asIdx, scope)
					for idx := range cols {
						if strings.EqualFold(cols[idx].name, targetName) {
							cols[idx].ph = repPH
							cols[idx].colType = repCT
							cols[idx].jsonDecode = repDec
						}
					}
				}
			}
			k = closeIdx + 1

		case "APPLY":
			// APPLY transforms every column via a function; clear hints conservatively
			// unless it's a known hint-preserving scalar function.
			k++
			fnName := ""
			if k < end && t.tokens[k].Kind == tokLParen {
				closeIdx := t.matchParen[k]
				if k+1 < closeIdx && !t.hasTopLevelArrow(k+1, closeIdx) {
					fnName = t.tokens[k+1].Value
				}
				k = closeIdx + 1
			} else if k < end {
				fnName = t.tokens[k].Value
				k++
			}
			if !isHintPreservingSingleArgFunc(fnName) {
				for idx := range cols {
					cols[idx].ph = nil
					cols[idx].jsonDecode = jsonDecodeNone
				}
			}

		default:
			return cols
		}
	}

	return cols
}

// resolveExprPathHints resolves the full []PathHint for a ClickHouse expression
// token slice `[start, end)` in scope.
func (t *transpiler) resolveExprPathHints(start, end int, scope *hintScope) []PathHint {
	if start >= end {
		return nil
	}

	// Unwrap redundant outer parentheses: `(expr)`
	for start < end && t.tokens[start].Kind == tokLParen && t.matchParen[start] == end-1 {
		start++
		end--
	}
	if start >= end {
		return nil
	}

	// Unwrap trailing ClickHouse `::Type` cast (e.g. `app_id::String`).
	if castIdx := t.findTrailingDoubleColon(start, end); castIdx > start {
		return t.resolveExprPathHints(start, castIdx, scope)
	}

	// Unwrap trailing bracket index access `base[idx]` (e.g. `attributes['_inngest.run.id']`, `event_ids[1]`, `inputs[1]`).
	if t.tokens[end-1].Kind == tokRBracket {
		if openIdx, ok := t.openParen[end-1]; ok && openIdx > start {
			baseHints := t.resolveExprPathHints(start, openIdx, scope)
			if len(baseHints) == 0 {
				return nil
			}
			if openIdx+2 == end-1 {
				idxTok := t.tokens[openIdx+1]
				switch idxTok.Kind {
				case tokString:
					return projectPathHints(baseHints, []PathSegment{seg(unquoteSQLString(idxTok.Value))})
				case tokNumber:
					return projectPathHints(baseHints, []PathSegment{wc})
				}
			}
			return nil
		}
	}

	// CASE WHEN ... THEN <e1> ... [ELSE <e2>] END -> preserve when non-null branches agree.
	if t.tokens[start].isKeyword("CASE") && t.tokens[end-1].isKeyword("END") {
		return t.resolveCasePathHints(start, end, scope)
	}

	// Function call: `fn(args...)` or parametric aggregate `fn(params...)(args...)`
	if (t.tokens[start].Kind == tokIdent || t.tokens[start].Kind == tokQuotedIdent) &&
		start+1 < end && t.tokens[start+1].Kind == tokLParen {
		close1 := t.matchParen[start+1]
		// Parametric aggregate: `groupArray(10)(id)`
		if close1+1 < end && t.tokens[close1+1].Kind == tokLParen && t.matchParen[close1+1] == end-1 {
			return t.resolveFuncPathHints(t.tokens[start].Value, close1+2, end-1, scope)
		}
		if close1 == end-1 {
			return t.resolveFuncPathHints(t.tokens[start].Value, start+2, close1, scope)
		}
	}

	// Bare identifier: `id`, `run_id`, `event_ids`, ARRAY JOIN alias `eid`, etc.
	if end-start == 1 && (t.tokens[start].Kind == tokIdent || t.tokens[start].Kind == tokQuotedIdent) {
		ph, _ := scope.lookupBareColumn(t.tokens[start].Value)
		return ph
	}

	// 2-part dotted identifier: `t.col`, dotted column name `sessions.id` / `sessions.key`,
	// or ARRAY JOIN tuple field access `session.key` / `session.id`.
	if end-start == 3 && t.tokens[start+1].Kind == tokDot &&
		(t.tokens[start].Kind == tokIdent || t.tokens[start].Kind == tokQuotedIdent) &&
		(t.tokens[start+2].Kind == tokIdent || t.tokens[start+2].Kind == tokQuotedIdent) {
		if ph, ok := scope.lookupTableColumn(t.tokens[start].Value, t.tokens[start+2].Value); ok {
			return ph
		}
		dotted := t.tokens[start].Value + "." + t.tokens[start+2].Value
		if ph, ok := scope.lookupBareColumn(dotted); ok {
			return ph
		}
		if scope.arrayJoinCols != nil {
			if basePH, ok := scope.arrayJoinCols[strings.ToLower(t.tokens[start].Value)]; ok && rootHintOf(basePH) == HintSession {
				field := strings.ToLower(t.tokens[start+2].Value)
				if field == "key" || field == "id" {
					return rootHint(HintSession)
				}
			}
		}
		return nil
	}

	// 3-part dotted identifier: `r.sessions.id` (table alias + ClickHouse Nested column name).
	if end-start == 5 && t.tokens[start+1].Kind == tokDot && t.tokens[start+3].Kind == tokDot &&
		(t.tokens[start].Kind == tokIdent || t.tokens[start].Kind == tokQuotedIdent) &&
		(t.tokens[start+2].Kind == tokIdent || t.tokens[start+2].Kind == tokQuotedIdent) &&
		(t.tokens[start+4].Kind == tokIdent || t.tokens[start+4].Kind == tokQuotedIdent) {
		dotted := t.tokens[start+2].Value + "." + t.tokens[start+4].Value
		if ph, ok := scope.lookupTableColumn(t.tokens[start].Value, dotted); ok {
			return ph
		}
		return nil
	}

	return nil
}

func (t *transpiler) findTrailingDoubleColon(start, end int) int {
	depth := 0
	last := -1
	for i := start; i < end; i++ {
		switch t.tokens[i].Kind {
		case tokLParen, tokLBracket:
			depth++
		case tokRParen, tokRBracket:
			depth--
		case tokDoubleColon:
			if depth == 0 {
				last = i
			}
		}
	}
	return last
}

func (t *transpiler) resolveCasePathHints(start, end int, scope *hintScope) []PathHint {
	var branches [][]PathHint
	depth := 0
	for i := start + 1; i < end-1; i++ {
		switch t.tokens[i].Kind {
		case tokLParen, tokLBracket:
			depth++
		case tokRParen, tokRBracket:
			depth--
		default:
			if depth != 0 || t.tokens[i].Kind != tokIdent {
				continue
			}
			kw := t.tokens[i].upper()
			if kw == "THEN" || kw == "ELSE" {
				bStart := i + 1
				bEnd := end - 1
				bDepth := 0
				for j := bStart; j < end-1; j++ {
					switch t.tokens[j].Kind {
					case tokLParen, tokLBracket:
						bDepth++
					case tokRParen, tokRBracket:
						bDepth--
					default:
						if bDepth == 0 && (t.tokens[j].isKeyword("WHEN") || t.tokens[j].isKeyword("ELSE") || t.tokens[j].isKeyword("END")) {
							bEnd = j
							j = end // break
						}
					}
				}
				if bStart < bEnd && (bEnd-bStart != 1 || !t.tokens[bStart].isKeyword("NULL")) {
					branches = append(branches, t.resolveExprPathHints(bStart, bEnd, scope))
				}
			}
		}
	}
	return reconcileBranchPathHints(branches)
}

func reconcileBranchPathHints(branches [][]PathHint) []PathHint {
	if len(branches) == 0 {
		return nil
	}
	firstRoot := rootHintOf(branches[0])
	if firstRoot == HintNone {
		return nil
	}
	for _, b := range branches[1:] {
		if rootHintOf(b) != firstRoot {
			return nil
		}
	}
	// If every branch has identical PathHints, keep all of them; otherwise keep agreed root hint.
	allSame := true
	for _, b := range branches[1:] {
		if len(b) != len(branches[0]) {
			allSame = false
			break
		}
		for i := range b {
			if b[i].Hint != branches[0][i].Hint || !pathsEqual(b[i].Path, branches[0][i].Path) {
				allSame = false
				break
			}
		}
		if !allSame {
			break
		}
	}
	if allSame {
		return branches[0]
	}
	return rootHint(firstRoot)
}

func (t *transpiler) resolveFuncPathHints(fnName string, argsStart, argsEnd int, scope *hintScope) []PathHint {
	lower := strings.ToLower(fnName)

	// CAST(expr AS Type) / TRY_CAST(expr AS Type)
	if (lower == "cast" || lower == "try_cast") && !t.hasTopLevelComma(argsStart, argsEnd) {
		if asIdx := t.findTopLevelKeyword(argsStart, argsEnd, "AS"); asIdx > argsStart {
			return t.resolveExprPathHints(argsStart, asIdx, scope)
		}
	}

	args := t.splitTopLevelCommas(argsStart, argsEnd)
	if len(args) == 0 {
		return nil
	}

	// Strip ClickHouse aggregate combinator suffixes (e.g. anyIf -> any, groupUniqArrayIf -> groupUniqArray).
	baseLower := stripAggregateCombinatorsLower(fnName)

	// 1. JSON path extraction (variadic string/integer keys):
	//    JSONExtractString(doc, 'k1', 'k2', ...)
	//    JSONExtract(doc, 'k1', ..., 'ClickHouseType')
	switch lower {
	case "jsonextractstring", "jsonextractraw", "jsonextractint", "jsonextractuint",
		"jsonextractfloat", "jsonextractbool", "jsonextractarrayraw",
		"simplejsonextractstring", "simplejsonextractraw",
		"visitparamextractstring", "visitparamextractraw", "jsonextract":
		baseHints := t.resolveExprPathHints(args[0][0], args[0][1], scope)
		if len(baseHints) == 0 {
			return nil
		}
		pathEnd := len(args)
		if lower == "jsonextract" && pathEnd >= 2 {
			// Last argument to JSONExtract(doc, [keys...,] 'TypeName') is the ClickHouse return type.
			pathEnd--
		}
		var segs []PathSegment
		for _, a := range args[1:pathEnd] {
			if a[1]-a[0] != 1 {
				return nil
			}
			tok := t.tokens[a[0]]
			switch tok.Kind {
			case tokString:
				segs = append(segs, seg(unquoteSQLString(tok.Value)))
			case tokNumber:
				segs = append(segs, wc)
			default:
				return nil
			}
		}
		return projectPathHints(baseHints, segs)

	case "json_value", "json_query":
		if len(args) < 2 || args[1][1]-args[1][0] != 1 || t.tokens[args[1][0]].Kind != tokString {
			return nil
		}
		baseHints := t.resolveExprPathHints(args[0][0], args[0][1], scope)
		if len(baseHints) == 0 {
			return nil
		}
		segs, collects := parseJSONPath(unquoteSQLString(t.tokens[args[1][0]].Value))
		return projectJSONSubPathHints(baseHints, segs, collects)
	}

	// 2. Array-unwrapping functions (strip one leading `wc`):
	//    arrayJoin(arr), arrayElement(arr, idx), arrayFirst(fn, arr), arrayLast(fn, arr)
	switch lower {
	case "arrayjoin", "arrayelement":
		return projectPathHints(t.resolveExprPathHints(args[0][0], args[0][1], scope), []PathSegment{wc})
	case "arrayfirst", "arraylast":
		if len(args) >= 2 {
			return projectPathHints(t.resolveExprPathHints(args[len(args)-1][0], args[len(args)-1][1], scope), []PathSegment{wc})
		}
		return nil
	}

	// 3. Array-wrapping aggregates (prepend `wc`):
	//    groupArray(x), groupUniqArray(x), groupArrayLast(x), array_agg(x), topK(n)(x), topKWeighted(n)(x, w)
	switch baseLower {
	case "grouparray", "groupuniqarray", "grouparraylast", "grouparraysample", "grouparraysorted", "array_agg", "topk", "topkweighted":
		return wrapArrayElementPathHints(t.resolveExprPathHints(args[0][0], args[0][1], scope))
	}

	// 4. Array-preserving transforms:
	switch lower {
	case "arraydistinct", "arraysort", "arrayreversesort", "arrayreverse", "arraycompact",
		"arrayslice", "arraypushback", "arraypushfront", "arraypopback", "arraypopfront", "arrayresize":
		return t.resolveExprPathHints(args[0][0], args[0][1], scope)
	case "arrayfilter":
		if len(args) >= 2 {
			return t.resolveExprPathHints(args[len(args)-1][0], args[len(args)-1][1], scope)
		}
		return nil
	}

	// 5. Conditional functions: if(cond, thenExpr, elseExpr), coalesce(a, b, ...)
	switch lower {
	case "if":
		if len(args) == 3 {
			var branches [][]PathHint
			for _, b := range args[1:] {
				if b[1]-b[0] != 1 || !t.tokens[b[0]].isKeyword("NULL") {
					branches = append(branches, t.resolveExprPathHints(b[0], b[1], scope))
				}
			}
			return reconcileBranchPathHints(branches)
		}
		return nil
	case "coalesce", "ifnull":
		var branches [][]PathHint
		for _, a := range args {
			if a[1]-a[0] != 1 || !t.tokens[a[0]].isKeyword("NULL") {
				branches = append(branches, t.resolveExprPathHints(a[0], a[1], scope))
			}
		}
		return reconcileBranchPathHints(branches)
	}

	// 6. Value-preserving aggregates & scalar wrappers (preserve arg 0's PathHints):
	if isHintPreservingSingleArgFunc(baseLower) || isHintPreservingSingleArgFunc(lower) {
		return t.resolveExprPathHints(args[0][0], args[0][1], scope)
	}

	return nil
}

func isHintPreservingSingleArgFunc(name string) bool {
	switch strings.ToLower(name) {
	case "any", "anylast", "anyheavy", "min", "max", "argmin", "argmax",
		"first_value", "last_value", "nth_value",
		"nullif", "assumenotnull", "tonullable", "tolowcardinality",
		"tostring", "touuid", "touuidornull", "touuidorzero",
		"cast", "try_cast", "accuratecast",
		"lower", "upper", "trim", "trimboth", "trimleft", "trimright", "ltrim", "rtrim":
		return true
	}
	return false
}

// stripAggregateCombinatorsLower strips return-type-preserving ClickHouse
// aggregate combinators (If, Distinct, OrDefault, OrNull) in PascalCase from
// fnName and returns the lowercased base aggregate name.
func stripAggregateCombinatorsLower(fnName string) string {
	s := fnName
	for {
		stripped := false
		for _, suffix := range []string{"Distinct", "OrDefault", "OrNull", "If"} {
			if len(s) > len(suffix) && strings.HasSuffix(s, suffix) {
				s = s[:len(s)-len(suffix)]
				stripped = true
				break
			}
		}
		if !stripped {
			break
		}
	}
	return strings.ToLower(s)
}

// bindArrayJoinHints parses an `ARRAY JOIN expr1 [AS a1], expr2 [AS a2]` list
// and records each unnested column's projected (`[wc]`-stripped) PathHints into
// scope.arrayJoinCols.
func (t *transpiler) bindArrayJoinHints(start, end int, scope *hintScope) {
	if scope.arrayJoinCols == nil {
		scope.arrayJoinCols = make(map[string][]PathHint)
	}
	if scope.arrayJoinDecoders == nil {
		scope.arrayJoinDecoders = make(map[string]jsonDecodeKind)
	}
	for _, it := range t.splitTopLevelCommas(start, end) {
		s, e := it[0], it[1]
		if s >= e {
			continue
		}
		exprEnd, alias := stripSelectAliasWithName(t.tokens, s, e)
		elemHints := projectPathHints(t.resolveExprPathHints(s, exprEnd, scope), []PathSegment{wc})
		elemDecode := jsonDecodeNone
		if t.resolveExprJSONDecode(s, exprEnd, scope) == jsonDecodeStringArray {
			elemDecode = jsonDecodeValue
		}
		target := alias
		if target == "" {
			target = inferSelectItemName(t.tokens, s, exprEnd)
		}
		if target != "" {
			lower := strings.ToLower(target)
			scope.arrayJoinCols[lower] = elemHints
			scope.arrayJoinDecoders[lower] = elemDecode
		}
	}
}

// reconcileUnionTables merges the derived logicalTables of UNION / INTERSECT /
// EXCEPT branches positionally, keeping a column's root hint only when every
// branch independently agrees on it (matching DuckDB's unionColumnPathHints).
func reconcileUnionTables(branches []logicalTable) logicalTable {
	if len(branches) == 0 {
		return logicalTable{}
	}
	if len(branches) == 1 {
		return branches[0]
	}
	n := len(branches[0].columnOrder)
	for _, br := range branches[1:] {
		if len(br.columnOrder) < n {
			n = len(br.columnOrder)
		}
	}
	out := logicalTable{
		columnOrder:    make([]string, n),
		columns:        make(map[string]knownColumn, n),
		orderedColumns: make([]knownColumn, n),
	}
	for i := 0; i < n; i++ {
		colName := branches[0].columnOrder[i]
		out.columnOrder[i] = colName
		first := branches[0].columnAt(i)
		h := rootHintOf(first.pathHints)
		ct := first.colType
		dec := first.jsonDecode
		for _, br := range branches[1:] {
			brCol := br.columnAt(i)
			if h != HintNone && rootHintOf(brCol.pathHints) != h {
				h = HintNone
			}
			if ct != ColumnTypeUnknown && brCol.colType != ct {
				ct = ColumnTypeUnknown
			}
			if dec != jsonDecodeNone && brCol.jsonDecode != dec {
				dec = jsonDecodeNone
			}
		}
		kc := knownColumn{colType: ct, pathHints: rootHint(h), jsonDecode: dec}
		out.orderedColumns[i] = kc
		if _, exists := out.columns[colName]; !exists {
			out.columns[colName] = kc
		}
	}
	return out
}

func logicalTablePathHints(tbl logicalTable) [][]PathHint {
	if len(tbl.columnOrder) == 0 {
		return nil
	}
	out := make([][]PathHint, len(tbl.columnOrder))
	for i := range tbl.columnOrder {
		out[i] = tbl.columnAt(i).pathHints
	}
	return out
}

func logicalTableColumnTypes(tbl logicalTable) []ColumnType {
	if len(tbl.columnOrder) == 0 {
		return nil
	}
	out := make([]ColumnType, len(tbl.columnOrder))
	for i := range tbl.columnOrder {
		out[i] = tbl.columnAt(i).colType
	}
	return out
}

func logicalTableColumnDecoders(tbl logicalTable) []jsonDecodeKind {
	if len(tbl.columnOrder) == 0 {
		return nil
	}
	out := make([]jsonDecodeKind, len(tbl.columnOrder))
	for i := range tbl.columnOrder {
		out[i] = tbl.columnAt(i).jsonDecode
	}
	return out
}

// resolveExprJSONDecode resolves whether a projected expression reads a
// JSON-encoded ClickHouse text column (or array/map thereof) that Execute
// should parse into structured JSON values.
func (t *transpiler) resolveExprJSONDecode(start, end int, scope *hintScope) jsonDecodeKind {
	for start < end && t.tokens[start].Kind == tokLParen && t.matchParen[start] == end-1 {
		start++
		end--
	}
	if start >= end {
		return jsonDecodeNone
	}
	if t.tokens[end-1].Kind == tokRBracket {
		if openIdx, ok := t.openParen[end-1]; ok && openIdx > start && openIdx+2 == end-1 {
			baseDec := t.resolveExprJSONDecode(start, openIdx, scope)
			idxTok := t.tokens[openIdx+1]
			switch {
			case baseDec == jsonDecodeStringArray && idxTok.Kind == tokNumber:
				return jsonDecodeValue
			case baseDec == jsonDecodeAttrMap && idxTok.Kind == tokString:
				return jsonDecodeObjectOrArray
			}
		}
		return jsonDecodeNone
	}
	if end-start == 1 && (t.tokens[start].Kind == tokIdent || t.tokens[start].Kind == tokQuotedIdent) {
		rawName := t.tokens[start].Value
		if scope.arrayJoinDecoders != nil {
			if dec, ok := scope.arrayJoinDecoders[strings.ToLower(rawName)]; ok {
				return dec
			}
		}
		for _, tbl := range scope.order {
			if col, ok := tbl.column(rawName); ok {
				return col.jsonDecode
			}
		}
		return jsonDecodeNone
	}
	if end-start == 3 &&
		(t.tokens[start].Kind == tokIdent || t.tokens[start].Kind == tokQuotedIdent) &&
		t.tokens[start+1].Kind == tokDot &&
		(t.tokens[start+2].Kind == tokIdent || t.tokens[start+2].Kind == tokQuotedIdent) {
		tblName := strings.ToLower(t.tokens[start].Value)
		rawCol := t.tokens[start+2].Value
		if tbl, ok := scope.tables[tblName]; ok {
			if col, ok := tbl.column(rawCol); ok {
				return col.jsonDecode
			}
		}
	}
	return jsonDecodeNone
}

// resolveExprColumnType resolves the declared schema ColumnType for direct
// column references (col or tbl.col) so JSON-text ClickHouse columns (such as
// events.data, runs.output, runs.error) preserve ColumnTypeJSON in query
// results.
func (t *transpiler) resolveExprColumnType(start, end int, scope *hintScope) ColumnType {
	for start < end && t.tokens[start].Kind == tokLParen && t.matchParen[start] == end-1 {
		start++
		end--
	}
	if start >= end {
		return ColumnTypeUnknown
	}
	if t.tokens[end-1].Kind == tokRBracket {
		if openIdx, ok := t.openParen[end-1]; ok && openIdx > start && openIdx+2 == end-1 {
			if t.resolveExprJSONDecode(start, openIdx, scope) == jsonDecodeStringArray && t.tokens[openIdx+1].Kind == tokNumber {
				return ColumnTypeJSON
			}
		}
		return ColumnTypeUnknown
	}
	if end-start == 1 && (t.tokens[start].Kind == tokIdent || t.tokens[start].Kind == tokQuotedIdent) {
		rawName := t.tokens[start].Value
		if scope.arrayJoinDecoders != nil {
			if dec, ok := scope.arrayJoinDecoders[strings.ToLower(rawName)]; ok {
				if dec == jsonDecodeValue {
					return ColumnTypeJSON
				}
				return ColumnTypeUnknown
			}
		}
		for _, tbl := range scope.order {
			if col, ok := tbl.column(rawName); ok {
				return col.colType
			}
		}
		return ColumnTypeUnknown
	}
	if end-start == 3 &&
		(t.tokens[start].Kind == tokIdent || t.tokens[start].Kind == tokQuotedIdent) &&
		t.tokens[start+1].Kind == tokDot &&
		(t.tokens[start+2].Kind == tokIdent || t.tokens[start+2].Kind == tokQuotedIdent) {
		tblName := strings.ToLower(t.tokens[start].Value)
		rawCol := t.tokens[start+2].Value
		if tbl, ok := scope.tables[tblName]; ok {
			if col, ok := tbl.column(rawCol); ok {
				return col.colType
			}
		}
	}
	return ColumnTypeUnknown
}

func checkNestingBudget(tokens []token, maxDepth int) error {
	depth := 0
	for _, tok := range tokens {
		switch tok.Kind {
		case tokLParen, tokLBracket:
			depth++
			if depth > maxDepth {
				return &ValidationError{
					Pos:     tok.Start,
					End:     tok.End,
					Code:    "query-too-complex",
					Message: fmt.Sprintf("query exceeds maximum nesting depth of %d", maxDepth),
				}
			}
		case tokRParen, tokRBracket:
			if depth > 0 {
				depth--
			}
		}
	}
	return nil
}

func renameLogicalTableColumns(tbl logicalTable, colNames []string) logicalTable {
	if len(colNames) == 0 || len(tbl.columnOrder) == 0 {
		return tbl
	}
	out := logicalTable{
		columnOrder:    make([]string, len(tbl.columnOrder)),
		columns:        make(map[string]knownColumn, len(tbl.columnOrder)),
		orderedColumns: make([]knownColumn, len(tbl.columnOrder)),
	}
	for i, orig := range tbl.columnOrder {
		name := orig
		if i < len(colNames) && colNames[i] != "" {
			name = colNames[i]
		}
		kc := tbl.columnAt(i)
		out.columnOrder[i] = name
		out.orderedColumns[i] = kc
		if _, exists := out.columns[name]; !exists {
			out.columns[name] = kc
		}
	}
	return out
}

func stripSelectAliasWithName(tokens []token, start, end int) (exprEnd int, alias string) {
	if end-start >= 3 && tokens[end-2].isKeyword("AS") && (tokens[end-1].Kind == tokIdent || tokens[end-1].Kind == tokQuotedIdent) {
		return end - 2, tokens[end-1].Value
	}
	if end-start >= 2 && (tokens[end-1].Kind == tokIdent || tokens[end-1].Kind == tokQuotedIdent) {
		prev := tokens[end-2]
		if prev.Kind == tokIdent || prev.Kind == tokQuotedIdent || prev.Kind == tokRParen || prev.Kind == tokRBracket {
			if !slices.Contains([]string{"AND", "OR", "NOT", "IS", "IN", "LIKE", "ILIKE", "END", "FROM", "WHERE"}, prev.upper()) {
				return end - 1, tokens[end-1].Value
			}
		}
	}
	return end, ""
}

func inferSelectItemName(tokens []token, start, end int) string {
	if start >= end {
		return ""
	}
	// Bare ident: `id`
	if end-start == 1 && (tokens[start].Kind == tokIdent || tokens[start].Kind == tokQuotedIdent) {
		return tokens[start].Value
	}
	// Dotted 2-part: `t.col` -> `col`, or `sessions.id` -> `sessions.id`
	if end-start == 3 && tokens[start+1].Kind == tokDot &&
		(tokens[start].Kind == tokIdent || tokens[start].Kind == tokQuotedIdent) &&
		(tokens[start+2].Kind == tokIdent || tokens[start+2].Kind == tokQuotedIdent) {
		if strings.EqualFold(tokens[start].Value, "sessions") {
			return tokens[start].Value + "." + tokens[start+2].Value
		}
		return tokens[start+2].Value
	}
	// Dotted 3-part: `r.sessions.id` -> `sessions.id`
	if end-start == 5 && tokens[start+1].Kind == tokDot && tokens[start+3].Kind == tokDot &&
		(tokens[start+2].Kind == tokIdent || tokens[start+2].Kind == tokQuotedIdent) &&
		(tokens[start+4].Kind == tokIdent || tokens[start+4].Kind == tokQuotedIdent) {
		return tokens[start+2].Value + "." + tokens[start+4].Value
	}
	return ""
}

// unquoteSQLString strips surrounding single quotes and unescapes '' and \' / \\
// from a lexer tokString value.
func unquoteSQLString(raw string) string {
	if len(raw) < 2 || raw[0] != '\'' || raw[len(raw)-1] != '\'' {
		return raw
	}
	body := raw[1 : len(raw)-1]
	if !strings.ContainsAny(body, "'\\") {
		return body
	}
	var b strings.Builder
	b.Grow(len(body))
	for i := 0; i < len(body); i++ {
		ch := body[i]
		if ch == '\\' && i+1 < len(body) {
			i++
			b.WriteByte(body[i])
			continue
		}
		if ch == '\'' && i+1 < len(body) && body[i+1] == '\'' {
			i++
			b.WriteByte('\'')
			continue
		}
		b.WriteByte(ch)
	}
	return b.String()
}
