package insights

import (
	"fmt"
	"strings"
)

var allowedViewByName = func() map[string]logicalTable {
	m := make(map[string]logicalTable, len(logicalTables))
	for _, tbl := range logicalTables {
		m[tbl.view] = tbl
	}
	return m
}()

var allowedRenderedParams = map[string]bool{
	"{account_id:String}":                 true,
	"{env_id:String}":                     true,
	"{history_lower_bound:Int64}":         true,
	"{history_upper_bound:Int64}":         true,
	"{history_lower_bound_run_id:String}": true,
	"{history_upper_bound_run_id:String}": true,
}

// verifyRenderedSQL is a defense-in-depth, fail-closed post-transpile check
// over the final rendered SQL string. It re-lexes the emitted SQL independently
// and verifies that:
//   - no comments, semicolons, NUL bytes, or '$' heredoc tokens survive,
//   - every `{...}` placeholder is one of the exact bound tenant/history view parameters,
//   - every FROM/JOIN table reference is either a known parameterized insights_*
//     view call (with exact tenant/history bindings) or a mangled table CTE
//     (__inngest_cte_<N>) defined in a lexically enclosing (non-set-op-sibling)
//     WITH clause,
//   - no branch-local WITH appears in a later set-operation arm,
//   - every IN / IN-family function call has a safe RHS (never a bare or
//     dot-qualified table identifier or alias).
func verifyRenderedSQL(rewritten string) error {
	tokens, err := lexSQL(rewritten)
	if err != nil {
		return fmt.Errorf("insights: rendered SQL failed lexical verification: %w", err)
	}
	if len(tokens) == 0 {
		return fmt.Errorf("insights: rendered SQL is empty")
	}

	matchParen, openParen, err := buildDelimiterMaps(tokens)
	if err != nil {
		return fmt.Errorf("insights: rendered SQL has unbalanced delimiters: %w", err)
	}

	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if tok.HadComment {
			return fmt.Errorf("insights: rendered SQL unexpectedly contains comment trivia")
		}
		if tok.Kind == tokSemicolon {
			return fmt.Errorf("insights: rendered SQL unexpectedly contains ';'")
		}
		if tok.Kind == tokRBrace {
			return fmt.Errorf("insights: rendered SQL contains unmatched '}'")
		}
		if tok.Kind == tokLBrace {
			// Must match exact `{name:Type}` parameter syntax.
			closeBrace := -1
			for j := i + 1; j < len(tokens); j++ {
				if tokens[j].Kind == tokRBrace {
					closeBrace = j
					break
				}
				if tokens[j].Kind == tokLBrace {
					return fmt.Errorf("insights: rendered SQL contains nested '{'")
				}
			}
			if closeBrace < 0 {
				return fmt.Errorf("insights: rendered SQL contains unclosed '{'")
			}
			rawParam := rewritten[tok.Start.Offset:tokens[closeBrace].End.Offset]
			if !allowedRenderedParams[rawParam] {
				return fmt.Errorf("insights: rendered SQL contains unexpected query parameter %q", rawParam)
			}
			i = closeBrace
		}
	}

	v := &renderedVerifier{
		src:        rewritten,
		tokens:     tokens,
		matchParen: matchParen,
		openParen:  openParen,
	}
	if err := v.verifyQuery(0, len(tokens), nil); err != nil {
		return fmt.Errorf("insights: rendered SQL failed isolation verification: %w", err)
	}
	return nil
}

type renderedVerifier struct {
	src        string
	tokens     []token
	matchParen map[int]int
	openParen  map[int]int
}

func cloneVerifiedCTEs(src map[string]bool) map[string]bool {
	dst := make(map[string]bool, len(src)+4)
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func (v *renderedVerifier) verifyQuery(start, end int, outerCTEs map[string]bool) error {
	if start >= end {
		return fmt.Errorf("empty query segment")
	}

	localCTEs := cloneVerifiedCTEs(outerCTEs)
	i := start

	if v.tokens[i].isKeyword("WITH") {
		nextIdx, err := v.verifyWithClause(i, end, localCTEs)
		if err != nil {
			return err
		}
		i = nextIdx
	}
	if i >= end {
		return fmt.Errorf("WITH clause without query body")
	}

	// Split set-operation branches at depth 0.
	type span struct{ start, end int }
	var branches []span
	branchStart := i
	depth := 0
	for k := i; k < end; k++ {
		tok := v.tokens[k]
		switch tok.Kind {
		case tokLParen, tokLBracket:
			depth++
			continue
		case tokRParen, tokRBracket:
			depth--
			continue
		}
		if depth != 0 {
			continue
		}
		kw := tok.upper()
		if kw == "UNION" || kw == "INTERSECT" || (kw == "EXCEPT" && !v.isColumnTransformerExcept(k, branchStart)) {
			branches = append(branches, span{start: branchStart, end: k})
			k++
			if k < end && (v.tokens[k].isKeyword("ALL") || v.tokens[k].isKeyword("DISTINCT")) {
				k++
			}
			branchStart = k
			k--
		}
	}
	branches = append(branches, span{start: branchStart, end: end})

	for bi, br := range branches {
		if br.start >= br.end {
			return fmt.Errorf("empty set-operation branch")
		}
		branchCTEs := outerCTEs
		if bi == 0 {
			branchCTEs = localCTEs
		}
		first := v.tokens[br.start]
		if first.Kind == tokLParen {
			closeIdx := v.matchParen[br.start]
			if err := v.verifyQuery(br.start+1, closeIdx, branchCTEs); err != nil {
				return err
			}
			if closeIdx+1 < br.end {
				if err := v.verifyExprs(closeIdx+1, br.end, branchCTEs); err != nil {
					return err
				}
			}
			continue
		}
		if first.isKeyword("WITH") {
			return fmt.Errorf("unexpected branch-local WITH in set-operation arm %d", bi)
		}
		if !first.isKeyword("SELECT") {
			return fmt.Errorf("unexpected statement start %q", first.Raw)
		}
		if err := v.verifySelectBranch(br.start, br.end, branchCTEs); err != nil {
			return err
		}
	}
	return nil
}

func (v *renderedVerifier) verifyWithClause(start, end int, ctes map[string]bool) (int, error) {
	i := start + 1
	for i < end {
		if v.tokens[i].isKeyword("SELECT") {
			return i, nil
		}
		// Standard table CTE: __inngest_cte_N [(cols)] AS [[NOT] MATERIALIZED] (subquery)
		if nextIdx, ok, err := v.tryVerifyTableCTE(i, end, ctes); err != nil {
			return 0, err
		} else if ok {
			i = nextIdx
			if i < end && v.tokens[i].Kind == tokComma {
				i++
				continue
			}
			return i, nil
		}
		// Expression CTE: expr AS alias
		exprStart := i
		foundAlias := -1
		depth := 0
		for k := i; k < end; k++ {
			tok := v.tokens[k]
			switch tok.Kind {
			case tokLParen, tokLBracket:
				depth++
				continue
			case tokRParen, tokRBracket:
				depth--
				continue
			}
			if depth != 0 {
				continue
			}
			if tok.isKeyword("AS") && k+1 < end && (v.tokens[k+1].Kind == tokIdent || v.tokens[k+1].Kind == tokQuotedIdent) {
				after := k + 2
				if after >= end || v.tokens[after].Kind == tokComma || v.tokens[after].isKeyword("SELECT") || v.tokens[after].Kind == tokLParen {
					foundAlias = k
					break
				}
			}
			if tok.isKeyword("SELECT") {
				break
			}
		}
		if foundAlias < 0 {
			if v.tokens[i].Kind == tokLParen && i+1 < end && (v.tokens[i+1].isKeyword("SELECT") || v.tokens[i+1].isKeyword("WITH")) {
				return i, nil
			}
			return 0, fmt.Errorf("malformed WITH clause in rendered SQL")
		}
		if err := v.verifyExprs(exprStart, foundAlias, ctes); err != nil {
			return 0, err
		}
		i = foundAlias + 2
		if i < end && v.tokens[i].Kind == tokComma {
			i++
			continue
		}
		return i, nil
	}
	return i, nil
}

func (v *renderedVerifier) tryVerifyTableCTE(i, end int, ctes map[string]bool) (int, bool, error) {
	if i >= end || (v.tokens[i].Kind != tokIdent && v.tokens[i].Kind != tokQuotedIdent) {
		return 0, false, nil
	}
	name := v.tokens[i].Value
	k := i + 1
	hasColList := false
	colOpen, colClose := 0, 0
	if k < end && v.tokens[k].Kind == tokLParen {
		hasColList = true
		colOpen = k
		colClose = v.matchParen[k]
		k = colClose + 1
	}
	if k >= end || !v.tokens[k].isKeyword("AS") {
		return 0, false, nil
	}
	k++
	if k < end && v.tokens[k].isKeyword("NOT") {
		k++
	}
	if k < end && v.tokens[k].isKeyword("MATERIALIZED") {
		k++
	}
	if k >= end || v.tokens[k].Kind != tokLParen {
		return 0, false, nil
	}
	closeIdx := v.matchParen[k]
	if k+1 >= closeIdx {
		return 0, false, fmt.Errorf("empty CTE body in rendered SQL")
	}
	inner := v.tokens[k+1]
	if !inner.isKeyword("SELECT") && !inner.isKeyword("WITH") && inner.Kind != tokLParen {
		return 0, false, nil
	}
	if hasColList {
		if err := v.verifyPlainIdentList(colOpen+1, colClose, "CTE column list"); err != nil {
			return 0, false, err
		}
	}
	if !isMangledCTEName(name) {
		return 0, false, fmt.Errorf("unmangled table CTE %q in rendered SQL", name)
	}
	if err := v.verifyQuery(k+1, closeIdx, ctes); err != nil {
		return 0, false, err
	}
	ctes[name] = true
	return closeIdx + 1, true, nil
}

func (v *renderedVerifier) verifySelectBranch(start, end int, ctes map[string]bool) error {
	type clause struct {
		kind  string
		start int
		end   int
	}
	var clauses []clause
	depth := 0
	curKind := "SELECT"
	curStart := start + 1
	flush := func(nextKind string, pos int) {
		clauses = append(clauses, clause{kind: curKind, start: curStart, end: pos})
		curKind = nextKind
	}

	for i := start + 1; i < end; i++ {
		tok := v.tokens[i]
		switch tok.Kind {
		case tokLParen, tokLBracket:
			depth++
			continue
		case tokRParen, tokRBracket:
			depth--
			continue
		}
		if depth != 0 || tok.Kind != tokIdent {
			continue
		}
		if i > start && (v.tokens[i-1].Kind == tokDot || v.tokens[i-1].isKeyword("AS")) {
			continue
		}
		kw := tok.upper()
		switch kw {
		case "SETTINGS", "INTO", "OUTFILE", "PREWHERE":
			return fmt.Errorf("forbidden clause %s in rendered SQL", kw)
		case "FORMAT":
			if i+1 < end && v.tokens[i+1].Kind == tokLParen {
				continue
			}
			return fmt.Errorf("forbidden clause FORMAT in rendered SQL")
		case "FROM":
			if curKind != "SELECT" {
				return fmt.Errorf("unexpected FROM in rendered SQL")
			}
			flush("FROM", i)
			curStart = i + 1
		case "WHERE":
			flush("WHERE", i)
			curStart = i + 1
		case "GROUP":
			if i+1 < end && v.tokens[i+1].isKeyword("BY") {
				flush("GROUP", i)
				curStart = i + 2
				i++
			}
		case "HAVING":
			flush("HAVING", i)
			curStart = i + 1
		case "WINDOW":
			flush("WINDOW", i)
			curStart = i + 1
		case "QUALIFY":
			flush("QUALIFY", i)
			curStart = i + 1
		case "ORDER":
			if i+1 < end && v.tokens[i+1].isKeyword("BY") {
				flush("ORDER", i)
				curStart = i + 2
				i++
			}
		case "LIMIT":
			if v.isLimitByClause(i+1, end) {
				flush("LIMIT_BY", i)
				curStart = i + 1
			} else {
				flush("LIMIT", i)
				curStart = i + 1
			}
		case "OFFSET":
			if curKind != "LIMIT" && curKind != "LIMIT_BY" {
				flush("OFFSET", i)
				curStart = i + 1
			}
		}
	}
	clauses = append(clauses, clause{kind: curKind, start: curStart, end: end})

	for _, cl := range clauses {
		switch cl.kind {
		case "FROM":
			if err := v.verifyFromClause(cl.start, cl.end, ctes); err != nil {
				return err
			}
		case "LIMIT", "OFFSET":
			// Limit/offset clauses contain only integer literals/keywords.
			for k := cl.start; k < cl.end; k++ {
				if v.tokens[k].Kind == tokIdent {
					kw := v.tokens[k].upper()
					if kw == "SETTINGS" || kw == "FORMAT" || kw == "INTO" || kw == "OUTFILE" {
						return fmt.Errorf("forbidden clause %s after LIMIT/OFFSET", kw)
					}
				}
			}
		default:
			if err := v.verifyExprs(cl.start, cl.end, ctes); err != nil {
				return err
			}
		}
	}
	return nil
}

func (v *renderedVerifier) verifyFromClause(start, end int, ctes map[string]bool) error {
	i := start
	for i < end {
		nextIdx, err := v.verifyTableFactor(i, end, ctes)
		if err != nil {
			return err
		}
		i = nextIdx
		for i < end {
			tok := v.tokens[i]
			if tok.Kind == tokComma {
				i++
				break
			}
			if isArrayJoinStart(v.tokens, i, end) {
				i = skipArrayJoinKeywords(v.tokens, i, end)
				exprEnd := v.findNextFromBoundary(i, end, false)
				if err := v.verifyExprs(i, exprEnd, ctes); err != nil {
					return err
				}
				i = exprEnd
				continue
			}
			if joinAfter, ok := matchJoinKeywords(v.tokens, i, end); ok {
				nextFactor, err := v.verifyTableFactor(joinAfter, end, ctes)
				if err != nil {
					return err
				}
				i = nextFactor
				if i < end && (v.tokens[i].isKeyword("ON") || v.tokens[i].isKeyword("USING")) {
					exprEnd := v.findNextFromBoundary(i+1, end, true)
					if err := v.verifyExprs(i+1, exprEnd, ctes); err != nil {
						return err
					}
					i = exprEnd
				}
				continue
			}
			return fmt.Errorf("unexpected token %q in rendered FROM clause", tok.Raw)
		}
	}
	return nil
}

func (v *renderedVerifier) verifyTableFactor(i, end int, ctes map[string]bool) (int, error) {
	if i >= end {
		return 0, fmt.Errorf("missing table factor in rendered FROM clause")
	}
	tok := v.tokens[i]
	if tok.Kind == tokLParen {
		closeIdx := v.matchParen[i]
		if i+1 >= closeIdx {
			return 0, fmt.Errorf("empty parentheses in rendered FROM clause")
		}
		inner := v.tokens[i+1]
		if inner.isKeyword("SELECT") || inner.isKeyword("WITH") || inner.Kind == tokLParen {
			if err := v.verifyQuery(i+1, closeIdx, ctes); err != nil {
				return 0, err
			}
		} else {
			if err := v.verifyFromClause(i+1, closeIdx, ctes); err != nil {
				return 0, err
			}
		}
		return v.skipTableSuffixes(closeIdx+1, end), nil
	}

	if tok.Kind != tokIdent && tok.Kind != tokQuotedIdent {
		return 0, fmt.Errorf("unexpected table factor token %q", tok.Raw)
	}
	if i+1 < end && v.tokens[i+1].Kind == tokDot {
		return 0, fmt.Errorf("database-qualified table %q in rendered SQL", tok.Value)
	}

	// Case 1: Allowed parameterized view call insights_*(account_id=..., env_id=..., ...)
	if i+1 < end && v.tokens[i+1].Kind == tokLParen {
		tbl, ok := allowedViewByName[tok.Value]
		if !ok || tok.Kind != tokIdent {
			return 0, fmt.Errorf("disallowed table function %q in rendered SQL", tok.Value)
		}
		closeIdx := v.matchParen[i+1]
		gotCall := v.src[tok.Start.Offset:v.tokens[closeIdx].End.Offset]
		if gotCall != viewCallSQL(tbl) {
			return 0, fmt.Errorf("view call %q does not match expected parameterized view binding", gotCall)
		}
		return v.skipTableSuffixes(closeIdx+1, end), nil
	}

	// Case 2: Mangled table CTE defined in lexically enclosing WITH scope.
	if isMangledCTEName(tok.Value) && ctes[tok.Value] {
		return v.skipTableSuffixes(i+1, end), nil
	}

	return 0, fmt.Errorf("unremapped table identifier %q in rendered SQL", tok.Value)
}

func (v *renderedVerifier) skipTableSuffixes(i, end int) int {
	if i < end && v.tokens[i].isKeyword("AS") && i+1 < end && (v.tokens[i+1].Kind == tokIdent || v.tokens[i+1].Kind == tokQuotedIdent) {
		i += 2
	} else if i < end && isImplicitTableAlias(v.tokens, i, end) {
		i++
	}
	for i < end {
		if v.tokens[i].isKeyword("FINAL") {
			i++
			continue
		}
		if v.tokens[i].isKeyword("SAMPLE") {
			i++
			if i < end {
				i++
			}
			if i < end && v.tokens[i].Raw == "/" && i+1 < end {
				i += 2
			}
			if i < end && v.tokens[i].isKeyword("OFFSET") && i+1 < end {
				i += 2
			}
			continue
		}
		break
	}
	return i
}

func (v *renderedVerifier) findNextFromBoundary(start, end int, stopOnComma bool) int {
	depth := 0
	for i := start; i < end; i++ {
		tok := v.tokens[i]
		switch tok.Kind {
		case tokLParen, tokLBracket:
			depth++
			continue
		case tokRParen, tokRBracket:
			depth--
			continue
		}
		if depth != 0 {
			continue
		}
		if stopOnComma && tok.Kind == tokComma {
			return i
		}
		if isArrayJoinStart(v.tokens, i, end) {
			return i
		}
		if _, ok := matchJoinKeywords(v.tokens, i, end); ok {
			return i
		}
	}
	return end
}

func (v *renderedVerifier) verifyExprs(start, end int, ctes map[string]bool) error {
	for i := start; i < end; i++ {
		tok := v.tokens[i]

		if tok.Kind == tokDoubleColon {
			next, err := v.skipTypeExpr(i+1, end)
			if err != nil {
				return err
			}
			i = next - 1
			continue
		}

		// Wildcard `*` / `t.*` followed by optional column transformers (EXCEPT / REPLACE / APPLY).
		if tok.Kind == tokOperator && tok.Raw == "*" && v.isWildcardStar(i, start) {
			next, err := v.verifyColumnTransformers(i+1, end, ctes)
			if err != nil {
				return err
			}
			i = next - 1
			continue
		}

		if tok.Kind == tokLParen {
			closeIdx := v.matchParen[i]
			if i+1 < closeIdx {
				inner := v.tokens[i+1]
				if inner.isKeyword("SELECT") || inner.isKeyword("WITH") ||
					(inner.Kind == tokLParen && v.hasTopLevelSetOp(i+1, closeIdx)) {
					if err := v.verifyQuery(i+1, closeIdx, ctes); err != nil {
						return err
					}
					i = closeIdx
					continue
				}
				if inner.isKeyword("FROM") || isDisallowedStatementKeyword(inner.upper()) {
					return fmt.Errorf("forbidden %s inside parenthesized expression", inner.upper())
				}
			}
			continue
		}

		if tok.Kind == tokIdent && (i == start || (v.tokens[i-1].Kind != tokDot && !v.tokens[i-1].isKeyword("AS"))) {
			kw := tok.upper()
			switch kw {
			case "SETTINGS", "FORMAT", "OUTFILE":
				return fmt.Errorf("forbidden keyword %s in rendered expression", kw)
			case "INTO":
				if i+1 < end && (v.tokens[i+1].isKeyword("OUTFILE") || v.tokens[i+1].isKeyword("DUMPFILE") || v.tokens[i+1].isKeyword("TABLE")) {
					return fmt.Errorf("forbidden INTO clause in rendered expression")
				}
			case "FROM", "SELECT", "EXCEPT", "APPLY":
				return fmt.Errorf("unexpected %s keyword in rendered expression", kw)
			case "WITH":
				if i+1 < end && v.tokens[i+1].isKeyword("FILL") {
					return fmt.Errorf("forbidden WITH FILL in rendered expression")
				}
			case "CURRENT_USER", "USER", "SESSION_USER", "CURRENT_DATABASE", "CURRENT_SCHEMA",
				"CURRENT_ROLE", "CURRENT_ROLES", "ENABLED_ROLES", "DEFAULT_ROLES",
				"CURRENT_PROFILES", "ENABLED_PROFILES", "DEFAULT_PROFILES":
				if i+1 >= end || v.tokens[i+1].Kind != tokLParen {
					return fmt.Errorf("disallowed niladic function %q in rendered SQL", tok.Value)
				}
			case "IN":
				if v.isInfixIn(i, start) {
					rhs := i + 1
					if rhs >= end {
						return fmt.Errorf("missing IN operand in rendered SQL")
					}
					switch v.tokens[rhs].Kind {
					case tokLParen:
						closeIdx := v.matchParen[rhs]
						if err := v.verifyInParenRHS(rhs, closeIdx, ctes); err != nil {
							return err
						}
						i = closeIdx
						continue
					case tokLBracket:
						closeIdx := v.matchParen[rhs]
						if err := v.verifyExprs(rhs+1, closeIdx, ctes); err != nil {
							return err
						}
						i = closeIdx
						continue
					case tokIdent:
						if strings.EqualFold(v.tokens[rhs].Value, "tuple") && rhs+1 < end && v.tokens[rhs+1].Kind == tokLParen {
							closeIdx := v.matchParen[rhs+1]
							if err := v.verifyExprs(rhs+2, closeIdx, ctes); err != nil {
								return err
							}
							i = closeIdx
							continue
						}
						return fmt.Errorf("unsafe IN operand %q in rendered SQL", v.tokens[rhs].Raw)
					default:
						return fmt.Errorf("unsafe IN operand %q in rendered SQL", v.tokens[rhs].Raw)
					}
				}
				if i+1 < end && v.tokens[i+1].Kind == tokLParen {
					closeIdx := v.matchParen[i+1]
					if err := v.verifyInFunctionArgs(i+2, closeIdx, ctes); err != nil {
						return err
					}
					i = closeIdx
					continue
				}
			}
		}

		// ClickHouse COLUMNS(...) matcher with optional column transformers.
		if tok.Kind == tokIdent && tok.upper() == "COLUMNS" && i+1 < end && v.tokens[i+1].Kind == tokLParen {
			if i > start && v.tokens[i-1].Kind == tokDot {
				return fmt.Errorf("qualified COLUMNS() call in rendered SQL")
			}
			closeIdx := v.matchParen[i+1]
			next, err := v.verifyColumnTransformers(closeIdx+1, end, ctes)
			if err != nil {
				return err
			}
			i = next - 1
			continue
		}

		// Check all function calls (including quoted identifiers), IN-family,
		// arrayReduce*, keyword-argument forms, and CAST.
		if (tok.Kind == tokIdent || tok.Kind == tokQuotedIdent) && i+1 < end && v.tokens[i+1].Kind == tokLParen {
			if i > start && v.tokens[i-1].Kind == tokDot {
				return fmt.Errorf("qualified function call %q in rendered SQL", tok.Value)
			}
			if tok.Kind == tokIdent && isNonFunctionKeyword(tok.upper()) {
				continue
			}
			if !IsAllowedFunction(tok.Value) {
				return fmt.Errorf("disallowed function %q in rendered SQL", tok.Value)
			}
			closeIdx := v.matchParen[i+1]
			if isInFamilyFunction(tok.Value) {
				if err := v.verifyInFunctionArgs(i+2, closeIdx, ctes); err != nil {
					return err
				}
				i = closeIdx
				continue
			}
			if tok.Value == "arrayReduce" || tok.Value == "arrayReduceInRanges" {
				if err := v.verifyArrayReduceArgs(i+2, closeIdx, ctes); err != nil {
					return err
				}
				i = closeIdx
				continue
			}
			if tok.Kind == tokIdent {
				switch tok.upper() {
				case "EXTRACT", "SUBSTRING", "SUBSTR", "TRIM", "TRIMLEFT", "TRIMRIGHT", "TRIMBOTH":
					if !v.hasTopLevelComma(i+2, closeIdx) {
						if fromIdx := v.findTopLevelKeyword(i+2, closeIdx, "FROM"); fromIdx >= 0 {
							if err := v.verifyExprs(i+2, fromIdx, ctes); err != nil {
								return err
							}
							if err := v.verifyExprs(fromIdx+1, closeIdx, ctes); err != nil {
								return err
							}
							i = closeIdx
							continue
						}
					}
				case "POSITION":
					if !v.hasTopLevelComma(i+2, closeIdx) {
						if inIdx := v.findTopLevelKeyword(i+2, closeIdx, "IN"); inIdx >= 0 {
							precededByInMod := inIdx > i+2 && (v.tokens[inIdx-1].isKeyword("NOT") || v.tokens[inIdx-1].isKeyword("GLOBAL"))
							hasSecondIn := v.findTopLevelKeyword(inIdx+1, closeIdx, "IN") >= 0
							if !precededByInMod && !hasSecondIn {
								if err := v.verifyExprs(i+2, inIdx, ctes); err != nil {
									return err
								}
								if err := v.verifyExprs(inIdx+1, closeIdx, ctes); err != nil {
									return err
								}
								i = closeIdx
								continue
							}
						}
					}
				case "CAST", "TRY_CAST":
					if !v.hasTopLevelComma(i+2, closeIdx) {
						if asIdx := v.findTopLevelKeyword(i+2, closeIdx, "AS"); asIdx >= 0 {
							if err := v.verifyExprs(i+2, asIdx, ctes); err != nil {
								return err
							}
							next, err := v.skipTypeExpr(asIdx+1, closeIdx)
							if err != nil {
								return err
							}
							if next != closeIdx {
								return fmt.Errorf("unexpected token %q after CAST type in rendered SQL", v.tokens[next].Raw)
							}
							i = closeIdx
							continue
						}
					}
				}
			}
		}
	}
	return nil
}

func (v *renderedVerifier) verifyInParenRHS(openIdx, closeIdx int, ctes map[string]bool) error {
	s, e := openIdx+1, closeIdx
	for s < e && v.tokens[s].Kind == tokLParen && v.matchParen[s] == e-1 {
		s++
		e--
	}
	if s >= e {
		return fmt.Errorf("empty IN operand in rendered SQL")
	}
	first := v.tokens[s]
	if first.isKeyword("SELECT") || first.isKeyword("WITH") ||
		(first.Kind == tokLParen && v.hasTopLevelSetOp(s, e)) {
		return v.verifyQuery(s, e, ctes)
	}
	if first.isKeyword("FROM") || isDisallowedStatementKeyword(first.upper()) {
		return fmt.Errorf("forbidden %s inside IN operand", first.upper())
	}
	if v.findTopLevelKeyword(s, e, "AS") >= 0 {
		return fmt.Errorf("alias inside IN operand in rendered SQL")
	}
	if !v.hasTopLevelComma(s, e) && isBareOrQualifiedIdent(v.tokens, s, e) {
		return fmt.Errorf("table identifier inside IN operand in rendered SQL")
	}
	return v.verifyExprs(s, e, ctes)
}

func (v *renderedVerifier) verifyInFunctionArgs(start, end int, ctes map[string]bool) error {
	args := v.splitTopLevelCommas(start, end)
	if len(args) != 2 {
		return fmt.Errorf("in() requires 2 arguments in rendered SQL")
	}
	if err := v.verifyExprs(args[0][0], args[0][1], ctes); err != nil {
		return err
	}
	rhsStart, rhsEnd := args[1][0], args[1][1]
	if rhsStart >= rhsEnd {
		return fmt.Errorf("missing second argument to in() in rendered SQL")
	}
	switch v.tokens[rhsStart].Kind {
	case tokLParen:
		if v.matchParen[rhsStart] == rhsEnd-1 {
			return v.verifyInParenRHS(rhsStart, rhsEnd-1, ctes)
		}
	case tokLBracket:
		if v.matchParen[rhsStart] == rhsEnd-1 {
			return v.verifyExprs(rhsStart+1, rhsEnd-1, ctes)
		}
	case tokIdent:
		if strings.EqualFold(v.tokens[rhsStart].Value, "tuple") && rhsStart+1 < rhsEnd && v.tokens[rhsStart+1].Kind == tokLParen && v.matchParen[rhsStart+1] == rhsEnd-1 {
			return v.verifyExprs(rhsStart+2, rhsEnd-1, ctes)
		}
	}
	return fmt.Errorf("unsafe RHS to in() in rendered SQL")
}

func (v *renderedVerifier) isInfixIn(i, start int) bool {
	p := i - 1
	if p >= start && v.tokens[p].isKeyword("NOT") {
		p--
	}
	if p >= start && v.tokens[p].isKeyword("GLOBAL") {
		p--
	}
	if p < start {
		return false
	}
	prev := v.tokens[p]
	switch prev.Kind {
	case tokQuotedIdent, tokNumber, tokString, tokRParen, tokRBracket:
		return true
	case tokIdent:
		switch prev.upper() {
		case "AND", "OR", "NOT", "XOR", "WHERE", "PREWHERE", "HAVING",
			"QUALIFY", "ON", "WHEN", "THEN", "ELSE", "CASE", "BETWEEN",
			"SELECT", "DISTINCT", "ALL", "BY", "ORDER", "GROUP":
			return false
		}
		return true
	default:
		return false
	}
}

func (v *renderedVerifier) isColumnTransformerExcept(k, branchStart int) bool {
	if k <= branchStart {
		return false
	}
	prev := k - 1
	prevTok := v.tokens[prev]
	if prevTok.Kind == tokOperator && prevTok.Raw == "*" {
		return true
	}
	if prevTok.Kind == tokRParen {
		if openIdx, ok := v.openParen[prev]; ok && openIdx > branchStart {
			before := v.tokens[openIdx-1]
			if before.isKeyword("COLUMNS") || before.isKeyword("EXCEPT") || before.isKeyword("REPLACE") || before.isKeyword("APPLY") {
				return true
			}
			if before.isKeyword("STRICT") && openIdx-2 >= branchStart && (v.tokens[openIdx-2].isKeyword("EXCEPT") || v.tokens[openIdx-2].isKeyword("REPLACE")) {
				return true
			}
		}
	}
	if prevTok.Kind == tokIdent || prevTok.Kind == tokQuotedIdent {
		if prev-1 >= branchStart && (v.tokens[prev-1].isKeyword("APPLY") || v.tokens[prev-1].isKeyword("EXCEPT")) {
			return true
		}
		if prev-2 >= branchStart && v.tokens[prev-1].isKeyword("STRICT") && v.tokens[prev-2].isKeyword("EXCEPT") {
			return true
		}
	}
	return false
}

func (v *renderedVerifier) skipTypeExpr(start, end int) (int, error) {
	if start >= end {
		return start, fmt.Errorf("missing type after ::")
	}
	tok := v.tokens[start]
	if tok.Kind != tokIdent && tok.Kind != tokQuotedIdent {
		return start, fmt.Errorf("expected type name, got %q", tok.Raw)
	}
	if tok.Kind == tokIdent && (tok.isKeyword("SELECT") || tok.isKeyword("FROM") || tok.isKeyword("WITH") || isDisallowedStatementKeyword(tok.upper())) {
		return start, fmt.Errorf("unexpected keyword %q in type expression", tok.Raw)
	}
	i := start + 1
	for i < end && v.tokens[i].Kind == tokIdent {
		switch v.tokens[i].upper() {
		case "PRECISION", "VARYING", "INT", "INTEGER", "ZONE", "TIME", "WITH", "WITHOUT", "SIGNED", "UNSIGNED", "CHAR", "CHARACTER":
			i++
			continue
		}
		break
	}
	if i < end && v.tokens[i].Kind == tokLParen {
		closeIdx := v.matchParen[i]
		for k := i + 1; k < closeIdx; k++ {
			if v.tokens[k].Kind == tokIdent {
				kw := v.tokens[k].upper()
				if kw == "SELECT" || kw == "WITH" || kw == "FROM" ||
					kw == "UNION" || kw == "INTERSECT" || kw == "EXCEPT" ||
					kw == "SETTINGS" || kw == "FORMAT" || kw == "INTO" || kw == "OUTFILE" ||
					isDisallowedStatementKeyword(kw) {
					return 0, fmt.Errorf("unexpected subquery or keyword %q inside type expression", kw)
				}
			}
		}
		i = closeIdx + 1
	}
	return i, nil
}

func (v *renderedVerifier) isLimitByClause(start, end int) bool {
	depth := 0
	for i := start; i < end; i++ {
		tok := v.tokens[i]
		switch tok.Kind {
		case tokLParen, tokLBracket:
			depth++
			continue
		case tokRParen, tokRBracket:
			depth--
			continue
		}
		if depth != 0 || tok.Kind != tokIdent {
			continue
		}
		kw := tok.upper()
		if kw == "BY" {
			return true
		}
		if kw == "LIMIT" || kw == "SETTINGS" || kw == "FORMAT" || kw == "INTO" || kw == "UNION" || kw == "INTERSECT" || kw == "EXCEPT" {
			return false
		}
	}
	return false
}

func (v *renderedVerifier) isWildcardStar(i, start int) bool {
	if i == start {
		return true
	}
	prev := v.tokens[i-1]
	if prev.Kind == tokDot || prev.Kind == tokComma || prev.Kind == tokLParen || prev.Kind == tokLBracket {
		return true
	}
	if prev.isKeyword("DISTINCT") || prev.isKeyword("ALL") {
		return true
	}
	if prev.Kind == tokRParen {
		if openIdx, ok := v.openParen[i-1]; ok && openIdx >= start+2 &&
			v.tokens[openIdx-1].isKeyword("ON") && v.tokens[openIdx-2].isKeyword("DISTINCT") {
			return true
		}
	}
	return false
}

func (v *renderedVerifier) verifyColumnTransformers(i, end int, ctes map[string]bool) (int, error) {
	for i < end && v.tokens[i].Kind == tokIdent {
		kw := v.tokens[i].upper()
		switch kw {
		case "EXCEPT":
			i++
			if i < end && v.tokens[i].isKeyword("STRICT") {
				i++
			}
			if i >= end {
				return 0, fmt.Errorf("missing column list after EXCEPT transformer")
			}
			if v.tokens[i].Kind == tokLParen {
				closeIdx := v.matchParen[i]
				if err := v.verifyPlainIdentList(i+1, closeIdx, "EXCEPT"); err != nil {
					return 0, err
				}
				i = closeIdx + 1
			} else {
				if !isPlainColumnIdent(v.tokens[i]) {
					return 0, fmt.Errorf("invalid column identifier %q after EXCEPT transformer", v.tokens[i].Raw)
				}
				i++
			}
		case "REPLACE":
			i++
			if i < end && v.tokens[i].isKeyword("STRICT") {
				i++
			}
			if i >= end || v.tokens[i].Kind != tokLParen {
				return 0, fmt.Errorf("REPLACE transformer requires parens")
			}
			closeIdx := v.matchParen[i]
			for _, it := range v.splitTopLevelCommas(i+1, closeIdx) {
				asIdx := v.findLastTopLevelKeyword(it[0], it[1], "AS")
				if asIdx <= it[0] || asIdx+2 != it[1] || !isPlainColumnIdent(v.tokens[asIdx+1]) {
					return 0, fmt.Errorf("invalid REPLACE transformer item")
				}
				if err := v.verifyExprs(it[0], asIdx, ctes); err != nil {
					return 0, err
				}
			}
			i = closeIdx + 1
		case "APPLY":
			i++
			if i >= end {
				return 0, fmt.Errorf("missing function after APPLY transformer")
			}
			if v.tokens[i].Kind == tokLParen {
				closeIdx := v.matchParen[i]
				if i+1 >= closeIdx {
					return 0, fmt.Errorf("empty APPLY transformer")
				}
				if v.hasTopLevelArrow(i+1, closeIdx) {
					if err := v.verifyExprs(i+1, closeIdx, ctes); err != nil {
						return 0, err
					}
				} else {
					fnTok := v.tokens[i+1]
					if (fnTok.Kind != tokIdent && fnTok.Kind != tokQuotedIdent) || !IsAllowedFunction(fnTok.Value) {
						return 0, fmt.Errorf("disallowed function %q in APPLY transformer", fnTok.Raw)
					}
				}
				i = closeIdx + 1
			} else {
				fnTok := v.tokens[i]
				if (fnTok.Kind != tokIdent && fnTok.Kind != tokQuotedIdent) || !IsAllowedFunction(fnTok.Value) {
					return 0, fmt.Errorf("disallowed function %q in APPLY transformer", fnTok.Raw)
				}
				if i+1 < end && v.tokens[i+1].Kind == tokDot {
					return 0, fmt.Errorf("qualified function %q in APPLY transformer", fnTok.Value)
				}
				i++
			}
		default:
			return i, nil
		}
	}
	return i, nil
}

func (v *renderedVerifier) verifyArrayReduceArgs(start, end int, ctes map[string]bool) error {
	args := v.splitTopLevelCommas(start, end)
	if len(args) < 2 {
		return fmt.Errorf("arrayReduce requires at least 2 arguments")
	}
	first := args[0]
	if first[1]-first[0] != 1 || v.tokens[first[0]].Kind != tokString {
		return fmt.Errorf("arrayReduce first argument must be a string literal")
	}
	aggSpec := unquoteSQLString(v.tokens[first[0]].Value)
	aggName, ok := parseArrayReduceAggName(aggSpec)
	if !ok || !isAllowedAggregateFunction(aggName) {
		return fmt.Errorf("disallowed aggregate function %q in arrayReduce", aggSpec)
	}
	for _, a := range args[1:] {
		if err := v.verifyExprs(a[0], a[1], ctes); err != nil {
			return err
		}
	}
	return nil
}

func (v *renderedVerifier) verifyPlainIdentList(start, end int, ctxName string) error {
	if start >= end {
		return fmt.Errorf("%s list cannot be empty", ctxName)
	}
	expectIdent := true
	for k := start; k < end; k++ {
		tok := v.tokens[k]
		if expectIdent {
			if !isPlainColumnIdent(tok) {
				return fmt.Errorf("%s expects plain column identifiers, got %q", ctxName, tok.Raw)
			}
			expectIdent = false
		} else {
			if tok.Kind != tokComma {
				return fmt.Errorf("expected ',' in %s list, got %q", ctxName, tok.Raw)
			}
			expectIdent = true
		}
	}
	if expectIdent {
		return fmt.Errorf("trailing comma in %s list", ctxName)
	}
	return nil
}

func (v *renderedVerifier) hasTopLevelArrow(start, end int) bool {
	depth := 0
	for i := start; i < end; i++ {
		switch v.tokens[i].Kind {
		case tokLParen, tokLBracket:
			depth++
		case tokRParen, tokRBracket:
			depth--
		case tokArrow:
			if depth == 0 {
				return true
			}
		}
	}
	return false
}

func (v *renderedVerifier) findLastTopLevelKeyword(start, end int, kw string) int {
	depth := 0
	found := -1
	for i := start; i < end; i++ {
		switch v.tokens[i].Kind {
		case tokLParen, tokLBracket:
			depth++
		case tokRParen, tokRBracket:
			depth--
		default:
			if depth == 0 && v.tokens[i].isKeyword(kw) {
				found = i
			}
		}
	}
	return found
}

func (v *renderedVerifier) splitTopLevelCommas(start, end int) [][2]int {
	var out [][2]int
	depth := 0
	itemStart := start
	for i := start; i < end; i++ {
		switch v.tokens[i].Kind {
		case tokLParen, tokLBracket:
			depth++
		case tokRParen, tokRBracket:
			depth--
		case tokComma:
			if depth == 0 {
				if itemStart < i {
					out = append(out, [2]int{itemStart, i})
				}
				itemStart = i + 1
			}
		}
	}
	if itemStart < end {
		out = append(out, [2]int{itemStart, end})
	}
	return out
}

func (v *renderedVerifier) hasTopLevelComma(start, end int) bool {
	depth := 0
	for i := start; i < end; i++ {
		switch v.tokens[i].Kind {
		case tokLParen, tokLBracket:
			depth++
		case tokRParen, tokRBracket:
			depth--
		case tokComma:
			if depth == 0 {
				return true
			}
		}
	}
	return false
}

func (v *renderedVerifier) hasTopLevelSetOp(start, end int) bool {
	depth := 0
	for i := start; i < end; i++ {
		switch v.tokens[i].Kind {
		case tokLParen, tokLBracket:
			depth++
		case tokRParen, tokRBracket:
			depth--
		default:
			if depth == 0 && v.tokens[i].Kind == tokIdent {
				kw := v.tokens[i].upper()
				if kw == "UNION" || kw == "INTERSECT" || (kw == "EXCEPT" && !v.isColumnTransformerExcept(i, start)) {
					return true
				}
			}
		}
	}
	return false
}

func (v *renderedVerifier) findTopLevelKeyword(start, end int, kw string) int {
	depth := 0
	for i := start; i < end; i++ {
		switch v.tokens[i].Kind {
		case tokLParen, tokLBracket:
			depth++
		case tokRParen, tokRBracket:
			depth--
		default:
			if depth == 0 && v.tokens[i].isKeyword(kw) {
				return i
			}
		}
	}
	return -1
}
