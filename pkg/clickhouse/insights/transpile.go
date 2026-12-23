package insights

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"
	"github.com/oklog/ulid/v2"
)

const (
	// DefaultLimit is appended when the outermost query omits a LIMIT clause.
	DefaultLimit = 1000
	// MaxLimit is the maximum explicit LIMIT permitted on an Insights query.
	MaxLimit = 1000

	// defaultUpperBoundAhead extends the default upper history bound into the
	// future so dev-server runs queued with slight clock skew or scheduled ahead
	// remain immediately visible.
	defaultUpperBoundAhead = 24 * time.Hour

	// Parser safety budgets to prevent excessive CPU/memory consumption on
	// pathological or adversarial SQL inputs before query execution begins.
	maxQueryBytes   = 64 << 10 // 64 KiB
	maxQueryTokens  = 4096
	maxNestingDepth = 32
)

const availableTablesList = "events, extended_trace_spans, metadata, runs, step_attempts, steps"

// TranspileOption configures optional behavior of Transpile.
type TranspileOption func(*transpileConfig)

type transpileConfig struct {
	hasBounds bool
	boundFrom time.Time
	boundTo   time.Time
	now       time.Time
	maxLimit  int
}

// WithHistoryBounds overrides the default [0, now+24h] history bounds bound
// into the parameterized ClickHouse views.
func WithHistoryBounds(from, to time.Time) TranspileOption {
	return func(c *transpileConfig) {
		c.hasBounds = true
		c.boundFrom = from
		c.boundTo = to
	}
}

// WithNow overrides the reference timestamp used for default history bounds.
func WithNow(now time.Time) TranspileOption {
	return func(c *transpileConfig) {
		c.now = now
	}
}

// WithMaxLimit overrides the default/maximum row limit (default 1000).
func WithMaxLimit(limit int) TranspileOption {
	return func(c *transpileConfig) {
		if limit > 0 {
			c.maxLimit = limit
		}
	}
}

// TranspileResult is the validated, rewritten ClickHouse SQL query and all
// metadata needed to execute it safely and render API results.
type TranspileResult struct {
	SQL             string
	Params          clickhouse.Parameters
	PrimaryTable    string
	Tables          []string
	Limited         bool
	Start, End      Position
	ColumnPathHints [][]PathHint
	ColumnTypes     []ColumnType
	Hints           [][]PathHint
	Diagnostics     []Diagnostic

	wildcardTable  string
	columnDecoders []jsonDecodeKind
}

// Transpile validates user-supplied ClickHouse SQL against the Insights
// security and schema rules, rewrites logical table references to parameterized
// ClickHouse views (without _v3 suffixes), enforces row limits, and produces
// ClickHouse wire parameters for tenant isolation and history bounds.
func Transpile(sql string, accountID, envID uuid.UUID, opts ...TranspileOption) (*TranspileResult, error) {
	cfg := transpileConfig{
		now:      time.Now().UTC(),
		maxLimit: MaxLimit,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	if len(sql) > maxQueryBytes {
		return nil, &ValidationError{
			Pos:     Position{Offset: 0, Line: 1, Column: 1},
			End:     Position{Offset: maxQueryBytes, Line: 1, Column: 1},
			Code:    "query-too-large",
			Message: fmt.Sprintf("query exceeds maximum length of %d bytes", maxQueryBytes),
		}
	}

	tokens, err := lexSQL(sql)
	if err != nil {
		return nil, err
	}
	if len(tokens) == 0 {
		return nil, &ValidationError{
			Pos:     Position{Offset: 0, Line: 1, Column: 1},
			End:     Position{Offset: len(sql), Line: 1, Column: len(sql) + 1},
			Code:    "empty-query",
			Message: "query is empty",
		}
	}
	if len(tokens) > maxQueryTokens {
		return nil, &ValidationError{
			Pos:     tokens[0].Start,
			End:     tokens[len(tokens)-1].End,
			Code:    "query-too-complex",
			Message: fmt.Sprintf("query exceeds maximum token limit of %d", maxQueryTokens),
		}
	}
	if err := checkNestingBudget(tokens, maxNestingDepth); err != nil {
		return nil, err
	}

	// Capture full query span before trimming any optional trailing semicolon.
	fullStart := tokens[0].Start
	fullEnd := tokens[len(tokens)-1].End

	// Reject any raw ClickHouse query parameter syntax ({...}) outside strings
	// and comments so user SQL cannot spoof or override bound tenant parameters.
	for _, tok := range tokens {
		if tok.Kind == tokLBrace || tok.Kind == tokRBrace {
			return nil, &ValidationError{
				Pos:     tok.Start,
				End:     tok.End,
				Code:    "disallowed-parameter",
				Message: "query parameters ({...}) are not allowed",
			}
		}
	}

	// Reject multi-statements; allow at most a single trailing semicolon.
	if tokens[len(tokens)-1].Kind == tokSemicolon {
		tokens = tokens[:len(tokens)-1]
	}
	if len(tokens) == 0 {
		return nil, &ValidationError{
			Pos:     fullStart,
			End:     fullEnd,
			Code:    "empty-query",
			Message: "query is empty",
		}
	}
	for _, tok := range tokens {
		if tok.Kind == tokSemicolon {
			return nil, &ValidationError{
				Pos:     tok.Start,
				End:     tok.End,
				Code:    "multi-statement",
				Message: "multiple SQL statements are not allowed",
			}
		}
	}

	// Verify balanced parentheses and brackets upfront for clean error reporting.
	matchParen, openParen, err := buildDelimiterMaps(tokens)
	if err != nil {
		return nil, err
	}

	t := &transpiler{
		src:          sql,
		tokens:       tokens,
		matchParen:   matchParen,
		openParen:    openParen,
		replacements: make(map[int]string),
		seenTables:   make(map[string]bool),
		cteCounter:   nextSafeCTECounter(tokens),
		maxLimit:     cfg.maxLimit,
	}

	if err := t.parseQuery(0, len(tokens), nil, true); err != nil {
		return nil, err
	}

	// Build rendered SQL with comments stripped and table/CTE/limit replacements applied.
	rewritten := t.render()

	// Defense-in-depth fail-closed verification on the final rendered SQL.
	if err := verifyRenderedSQL(rewritten); err != nil {
		return nil, err
	}

	// Build ClickHouse wire parameters for the parameterized views.
	lowerMs, upperMs := int64(0), cfg.now.Add(defaultUpperBoundAhead).UnixMilli()
	if cfg.hasBounds {
		lowerMs = cfg.boundFrom.UnixMilli()
		upperMs = cfg.boundTo.UnixMilli()
		if lowerMs < 0 {
			lowerMs = 0
		}
		if upperMs < lowerMs {
			upperMs = lowerMs
		}
	}

	params := clickhouse.Parameters{
		"account_id":                 accountID.String(),
		"env_id":                     envID.String(),
		"history_lower_bound":        strconv.FormatInt(lowerMs, 10),
		"history_upper_bound":        strconv.FormatInt(upperMs, 10),
		"history_lower_bound_run_id": minULIDForTime(lowerMs),
		"history_upper_bound_run_id": maxULIDForTime(upperMs),
	}

	tables := t.usedTables
	if tables == nil {
		tables = []string{}
	}

	return &TranspileResult{
		SQL:             rewritten,
		Params:          params,
		PrimaryTable:    t.primaryTable,
		Tables:          tables,
		Limited:         t.outerLimited,
		Start:           fullStart,
		End:             fullEnd,
		ColumnPathHints: t.outerColumnPathHints,
		ColumnTypes:     t.outerColumnTypes,
		Hints:           t.outerColumnPathHints,
		Diagnostics:     t.diagnostics,
		wildcardTable:   t.outerWildcardTable,
		columnDecoders:  t.outerColumnDecoders,
	}, nil
}

func minULIDForTime(ms int64) string {
	if ms <= 0 {
		return "00000000000000000000000000"
	}
	var id ulid.ULID
	_ = id.SetTime(uint64(ms))
	return id.String()
}

func maxULIDForTime(ms int64) string {
	if ms < 0 {
		ms = 0
	}
	var id ulid.ULID
	_ = id.SetTime(uint64(ms))
	_ = id.SetEntropy([]byte{0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF})
	return id.String()
}

func buildDelimiterMaps(tokens []token) (map[int]int, map[int]int, error) {
	closeOf := make(map[int]int)
	openOf := make(map[int]int)
	type frame struct {
		idx  int
		kind tokenKind
	}
	var stack []frame

	for i, tok := range tokens {
		switch tok.Kind {
		case tokLParen, tokLBracket:
			stack = append(stack, frame{idx: i, kind: tok.Kind})
		case tokRParen:
			if len(stack) == 0 || stack[len(stack)-1].kind != tokLParen {
				return nil, nil, &ValidationError{
					Pos:     tok.Start,
					End:     tok.End,
					Code:    "syntax-error",
					Message: "unmatched ')'",
				}
			}
			open := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			closeOf[open.idx] = i
			openOf[i] = open.idx
		case tokRBracket:
			if len(stack) == 0 || stack[len(stack)-1].kind != tokLBracket {
				return nil, nil, &ValidationError{
					Pos:     tok.Start,
					End:     tok.End,
					Code:    "syntax-error",
					Message: "unmatched ']'",
				}
			}
			open := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			closeOf[open.idx] = i
			openOf[i] = open.idx
		}
	}
	if len(stack) > 0 {
		open := tokens[stack[len(stack)-1].idx]
		return nil, nil, &ValidationError{
			Pos:     open.Start,
			End:     open.End,
			Code:    "syntax-error",
			Message: fmt.Sprintf("unclosed %q", open.Raw),
		}
	}
	return closeOf, openOf, nil
}

type transpiler struct {
	src        string
	tokens     []token
	matchParen map[int]int
	openParen  map[int]int

	replacements map[int]string
	appendAfter  map[int]string
	usedTables   []string
	seenTables   map[string]bool
	primaryTable string
	diagnostics  []Diagnostic
	maxLimit     int

	outerHasLimit           bool
	outerHasWithTies        bool
	outerLimitCount         int64
	outerLimited            bool
	outerAppendLimit        bool
	outerWrapLimit          bool
	outerWrapLimitValue     int64
	outerNeedsWrapForOffset bool
	outerWildcardTable      string
	outerColumnPathHints    [][]PathHint
	outerColumnTypes        []ColumnType
	outerColumnDecoders     []jsonDecodeKind
	cteCounter              int
	lastDerivedTable        logicalTable
}

const mangledCTEPrefix = "__inngest_cte_"

type cteEntry struct {
	origName    string
	mangledName string
	table       logicalTable
}

func (t *transpiler) nextMangledCTEName() string {
	name := mangledCTEPrefix + strconv.Itoa(t.cteCounter)
	t.cteCounter++
	return name
}

// nextSafeCTECounter scans user tokens for any identifier matching
// __inngest_cte_<N> and returns max(N)+1 (or 0 if none exist) so mangled CTE
// names can never collide with user-supplied CTE names or table aliases.
func nextSafeCTECounter(tokens []token) int {
	next := 0
	for _, tok := range tokens {
		if tok.Kind != tokIdent && tok.Kind != tokQuotedIdent {
			continue
		}
		if n, ok := parseMangledCTENumber(tok.Value); ok && n+1 > next {
			next = n + 1
		}
	}
	return next
}

func parseMangledCTENumber(name string) (int, bool) {
	if !strings.HasPrefix(name, mangledCTEPrefix) {
		return 0, false
	}
	suffix := name[len(mangledCTEPrefix):]
	if len(suffix) == 0 {
		return 0, false
	}
	for i := 0; i < len(suffix); i++ {
		if suffix[i] < '0' || suffix[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(suffix)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func isMangledCTEName(name string) bool {
	_, ok := parseMangledCTENumber(name)
	return ok
}

func (t *transpiler) recordTable(tbl logicalTable) {
	if t.primaryTable == "" {
		t.primaryTable = tbl.name
	}
	if !t.seenTables[tbl.name] {
		t.seenTables[tbl.name] = true
		t.usedTables = append(t.usedTables, tbl.name)
	}
}

func (t *transpiler) render() string {
	var b strings.Builder
	if t.outerWrapLimit {
		b.WriteString("SELECT * FROM (")
	}
	for i, tok := range t.tokens {
		repl, hasRepl := t.replacements[i]
		if i > 0 {
			prev := t.tokens[i-1]
			if tok.HadComment {
				b.WriteByte(' ')
			} else {
				gap := t.src[prev.End.Offset:tok.Start.Offset]
				if gap == "" && hasRepl && len(repl) > 0 && isIdentStart(repl[0]) &&
					(prev.Kind == tokIdent || prev.Kind == tokNumber) {
					b.WriteByte(' ')
				} else {
					b.WriteString(gap)
				}
			}
		}
		if hasRepl {
			b.WriteString(repl)
		} else {
			b.WriteString(tok.Raw)
		}
		if suffix, ok := t.appendAfter[i]; ok {
			b.WriteString(suffix)
		}
	}
	if t.outerWrapLimit {
		fmt.Fprintf(&b, ") LIMIT %d", t.outerWrapLimitValue)
	} else if t.outerAppendLimit {
		fmt.Fprintf(&b, " LIMIT %d", t.maxLimit)
	}
	return b.String()
}

func viewCallSQL(tbl logicalTable) string {
	if tbl.hasRunIDBounds {
		return tbl.view + "(account_id={account_id:String}, env_id={env_id:String}, history_lower_bound={history_lower_bound:Int64}, history_upper_bound={history_upper_bound:Int64}, history_lower_bound_run_id={history_lower_bound_run_id:String}, history_upper_bound_run_id={history_upper_bound_run_id:String})"
	}
	return tbl.view + "(account_id={account_id:String}, env_id={env_id:String}, history_lower_bound={history_lower_bound:Int64}, history_upper_bound={history_upper_bound:Int64})"
}

func cloneCTEs(src map[string]cteEntry) map[string]cteEntry {
	dst := make(map[string]cteEntry, len(src)+4)
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

// parseQuery validates and rewrites one complete query (optional WITH clause +
// one or more SELECT / parenthesized-SELECT branches joined by UNION /
// INTERSECT / EXCEPT).
func (t *transpiler) parseQuery(start, end int, outerCTEs map[string]cteEntry, isOuter bool) error {
	if start >= end {
		return &ValidationError{
			Code:    "syntax-error",
			Message: "expected SELECT query",
		}
	}

	localCTEs := cloneCTEs(outerCTEs)
	i := start

	// Optional WITH clause (scopes only to the first branch of a set operation;
	// later set-operation branches only inherit outerCTEs).
	if t.tokens[i].isKeyword("WITH") {
		nextIdx, err := t.parseWithClause(i, end, localCTEs)
		if err != nil {
			return err
		}
		i = nextIdx
	}

	if i >= end {
		return &ValidationError{
			Pos:     t.tokens[start].Start,
			End:     t.tokens[end-1].End,
			Code:    "syntax-error",
			Message: "WITH clause must be followed by a SELECT query",
		}
	}

	// Split remaining tokens [i, end) into set-operation branches at depth 0.
	type branchSpan struct {
		start int
		end   int
	}
	var branches []branchSpan
	branchStart := i
	depth := 0
	for k := i; k < end; k++ {
		tok := t.tokens[k]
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
		if kw == "UNION" || kw == "INTERSECT" || (kw == "EXCEPT" && !t.isColumnTransformerExcept(k, branchStart)) {
			branches = append(branches, branchSpan{start: branchStart, end: k})
			k++
			if k < end && (t.tokens[k].isKeyword("ALL") || t.tokens[k].isKeyword("DISTINCT")) {
				k++
			}
			branchStart = k
			k-- // loop increment will advance to branchStart
		}
	}
	branches = append(branches, branchSpan{start: branchStart, end: end})

	if len(branches) == 0 {
		return &ValidationError{
			Pos:     t.tokens[i].Start,
			End:     t.tokens[end-1].End,
			Code:    "syntax-error",
			Message: "expected SELECT query",
		}
	}

	isSingleBranch := len(branches) == 1
	earlierBranchHadLimit := false
	branchTables := make([]logicalTable, 0, len(branches))
	for bi, br := range branches {
		if br.start >= br.end {
			pos := t.tokens[end-1].End
			if br.start < len(t.tokens) {
				pos = t.tokens[br.start].Start
			}
			return &ValidationError{
				Pos:     pos,
				End:     pos,
				Code:    "syntax-error",
				Message: "expected SELECT query after set operator",
			}
		}

		first := t.tokens[br.start]
		isLastBranch := bi == len(branches)-1
		// Query-local WITH CTEs bind only to branch 0 so set-operation siblings
		// (UNION / EXCEPT / INTERSECT) cannot inherit arm 1's CTEs.
		branchCTEs := outerCTEs
		if bi == 0 {
			branchCTEs = localCTEs
		}
		if !isLastBranch && t.findTopLevelKeyword(br.start, br.end, "LIMIT") >= 0 {
			earlierBranchHadLimit = true
		}
		if first.Kind == tokLParen {
			closeIdx := t.matchParen[br.start]
			// A parenthesized branch like (SELECT ...) optionally followed by trailing clauses.
			if err := t.parseQuery(br.start+1, closeIdx, branchCTEs, false); err != nil {
				return err
			}
			branchTables = append(branchTables, t.lastDerivedTable)
			if closeIdx+1 < br.end {
				// Validate any trailing clauses after ')' (e.g. ORDER BY / LIMIT, rejecting SETTINGS/FORMAT/INTO/FROM).
				if err := t.validateTrailingClauses(closeIdx+1, br.end, branchCTEs, isOuter && isLastBranch); err != nil {
					return err
				}
			}
			if isOuter && isLastBranch && !t.outerHasLimit {
				t.outerLimited = true
				t.outerWrapLimit = true
				t.outerWrapLimitValue = int64(t.maxLimit)
			}
			continue
		}

		if first.isKeyword("WITH") {
			return &ValidationError{
				Pos:     first.Start,
				End:     first.End,
				Code:    "unsupported-feature",
				Message: "WITH in a later set-operation arm is not supported",
			}
		}

		if !first.isKeyword("SELECT") {
			if isDisallowedStatementKeyword(first.upper()) {
				return &ValidationError{
					Pos:     first.Start,
					End:     first.End,
					Code:    "disallowed-statement",
					Message: fmt.Sprintf("%s statements are not allowed; only SELECT queries are supported", first.upper()),
				}
			}
			return &ValidationError{
				Pos:     first.Start,
				End:     first.End,
				Code:    "disallowed-statement",
				Message: fmt.Sprintf("expected SELECT or WITH, got %q", first.Raw),
			}
		}

		if err := t.parseSelectBranch(br.start, br.end, branchCTEs, isOuter && isLastBranch, isOuter && isSingleBranch); err != nil {
			return err
		}
		branchTables = append(branchTables, t.lastDerivedTable)
	}

	reconciled := reconcileUnionTables(branchTables)
	t.lastDerivedTable = reconciled

	if isOuter {
		if len(reconciled.columnOrder) > 0 {
			t.outerColumnPathHints = logicalTablePathHints(reconciled)
			t.outerColumnTypes = logicalTableColumnTypes(reconciled)
			t.outerColumnDecoders = logicalTableColumnDecoders(reconciled)
		}
		switch {
		case len(branches) > 1:
			t.outerAppendLimit = false
			t.outerWrapLimit = true
			if t.outerHasLimit && !t.outerHasWithTies && !earlierBranchHadLimit &&
				t.outerLimitCount >= 0 && t.outerLimitCount <= int64(t.maxLimit) {
				t.outerWrapLimitValue = t.outerLimitCount
			} else {
				t.outerWrapLimitValue = int64(t.maxLimit)
				if !t.outerHasLimit {
					t.outerLimited = true
				}
			}
		case t.outerHasWithTies:
			t.outerAppendLimit = false
			t.outerWrapLimit = true
			t.outerWrapLimitValue = int64(t.maxLimit)
		case t.outerWrapLimit:
			t.outerAppendLimit = false
		case !t.outerHasLimit && t.outerNeedsWrapForOffset:
			t.outerLimited = true
			t.outerAppendLimit = false
			t.outerWrapLimit = true
			t.outerWrapLimitValue = int64(t.maxLimit)
		case !t.outerHasLimit:
			t.outerLimited = true
			t.outerAppendLimit = true
		}
	}

	return nil
}

// isColumnTransformerExcept reports whether an EXCEPT keyword at token index k
// is a ClickHouse SELECT projection column transformer (e.g. `* EXCEPT (a)`,
// `t.* EXCEPT (a)`, `COLUMNS('...') EXCEPT (a)`, or chained after another
// EXCEPT/REPLACE/APPLY transformer) rather than a set-operation EXCEPT.
func (t *transpiler) isColumnTransformerExcept(k, branchStart int) bool {
	if k <= branchStart {
		return false
	}
	prev := k - 1
	prevTok := t.tokens[prev]
	if prevTok.Kind == tokOperator && prevTok.Raw == "*" {
		return true
	}
	if prevTok.Kind == tokRParen {
		if openIdx, ok := t.openParen[prev]; ok && openIdx > branchStart {
			before := t.tokens[openIdx-1]
			if before.isKeyword("COLUMNS") || before.isKeyword("EXCEPT") || before.isKeyword("REPLACE") || before.isKeyword("APPLY") {
				return true
			}
			if before.isKeyword("STRICT") && openIdx-2 >= branchStart && (t.tokens[openIdx-2].isKeyword("EXCEPT") || t.tokens[openIdx-2].isKeyword("REPLACE")) {
				return true
			}
		}
	}
	if prevTok.Kind == tokIdent || prevTok.Kind == tokQuotedIdent {
		if prev-1 >= branchStart && (t.tokens[prev-1].isKeyword("APPLY") || t.tokens[prev-1].isKeyword("EXCEPT")) {
			return true
		}
		if prev-2 >= branchStart && t.tokens[prev-1].isKeyword("STRICT") && t.tokens[prev-2].isKeyword("EXCEPT") {
			return true
		}
	}
	return false
}

// parseWithClause parses both standard SQL CTEs (`WITH cte AS (SELECT ...)`)
// and ClickHouse scalar CTEs (`WITH expr AS alias`).
func (t *transpiler) parseWithClause(start, end int, ctes map[string]cteEntry) (int, error) {
	i := start + 1 // skip WITH
	if i < end && t.tokens[i].isKeyword("RECURSIVE") {
		return 0, &ValidationError{
			Pos:     t.tokens[i].Start,
			End:     t.tokens[i].End,
			Code:    "unsupported-feature",
			Message: "recursive CTEs are not supported",
		}
	}

	for i < end {
		if t.tokens[i].isKeyword("SELECT") {
			return i, nil
		}

		// Standard SQL CTE: name [(col1, ...)] AS [[NOT] MATERIALIZED] ( subquery )
		if nextIdx, ok, err := t.tryParseStandardCTE(i, end, ctes); err != nil {
			return 0, err
		} else if ok {
			i = nextIdx
			if i < end && t.tokens[i].Kind == tokComma {
				i++
				continue
			}
			return i, nil
		}

		// ClickHouse scalar/expression CTE: expr AS alias
		// Scan at depth 0 for `AS <ident>` followed by `,` or `SELECT` or `(`.
		exprStart := i
		foundAlias := -1
		depth := 0
		for k := i; k < end; k++ {
			tok := t.tokens[k]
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
			if tok.isKeyword("AS") && k+1 < end && (t.tokens[k+1].Kind == tokIdent || t.tokens[k+1].Kind == tokQuotedIdent) {
				// Check if followed by ',' or SELECT or '(' or end.
				after := k + 2
				if after >= end || t.tokens[after].Kind == tokComma || t.tokens[after].isKeyword("SELECT") || t.tokens[after].Kind == tokLParen {
					foundAlias = k
					break
				}
			}
			if tok.isKeyword("SELECT") {
				break
			}
		}

		if foundAlias < 0 {
			// If we're at '(' starting a parenthesized SELECT right after WITH ...
			if t.tokens[i].Kind == tokLParen && i+1 < end && (t.tokens[i+1].isKeyword("SELECT") || t.tokens[i+1].isKeyword("WITH")) {
				return i, nil
			}
			return 0, &ValidationError{
				Pos:     t.tokens[i].Start,
				End:     t.tokens[i].End,
				Code:    "syntax-error",
				Message: "malformed WITH clause",
			}
		}

		if err := t.validateExprRange(exprStart, foundAlias, ctes); err != nil {
			return 0, err
		}
		i = foundAlias + 2
		if i < end && t.tokens[i].Kind == tokComma {
			i++
			continue
		}
		return i, nil
	}

	return i, nil
}

func (t *transpiler) tryParseStandardCTE(i, end int, ctes map[string]cteEntry) (int, bool, error) {
	if i >= end || (t.tokens[i].Kind != tokIdent && t.tokens[i].Kind != tokQuotedIdent) {
		return 0, false, nil
	}
	cteName := t.tokens[i].Value
	k := i + 1

	// Optional column alias list: cte (a, b) AS (...)
	var cteColAliases []string
	var cteColListOpen, cteColListClose int
	hasCTEColList := false
	if k < end && t.tokens[k].Kind == tokLParen {
		aliasClose := t.matchParen[k]
		hasCTEColList = true
		cteColListOpen = k
		cteColListClose = aliasClose
		for _, item := range t.splitTopLevelCommas(k+1, aliasClose) {
			if item[0] < item[1] {
				cteColAliases = append(cteColAliases, t.tokens[item[0]].Value)
			}
		}
		k = aliasClose + 1
	}

	if k >= end || !t.tokens[k].isKeyword("AS") {
		return 0, false, nil
	}
	k++ // skip AS

	// Optional [NOT] MATERIALIZED
	if k < end && t.tokens[k].isKeyword("NOT") {
		k++
	}
	if k < end && t.tokens[k].isKeyword("MATERIALIZED") {
		k++
	}

	if k >= end || t.tokens[k].Kind != tokLParen {
		return 0, false, nil
	}
	closeIdx := t.matchParen[k]
	// Verify body is a subquery (starts with SELECT, WITH, or '(') rather than a parenthesized expression.
	if k+1 >= closeIdx {
		return 0, false, &ValidationError{
			Pos:     t.tokens[k].Start,
			End:     t.tokens[closeIdx].End,
			Code:    "syntax-error",
			Message: fmt.Sprintf("CTE %q has empty body", cteName),
		}
	}
	innerFirst := t.tokens[k+1]
	if innerFirst.isKeyword("FROM") || isDisallowedStatementKeyword(innerFirst.upper()) {
		return 0, false, &ValidationError{
			Pos:     innerFirst.Start,
			End:     innerFirst.End,
			Code:    "disallowed-statement",
			Message: fmt.Sprintf("%s is not allowed inside a CTE body", innerFirst.upper()),
		}
	}
	if !innerFirst.isKeyword("SELECT") && !innerFirst.isKeyword("WITH") && innerFirst.Kind != tokLParen {
		return 0, false, nil
	}

	if hasCTEColList {
		if err := t.validatePlainIdentList(cteColListOpen+1, cteColListClose, "CTE column list"); err != nil {
			return 0, false, err
		}
	}

	if isReservedPhysicalTableName(cteName) {
		return 0, false, &ValidationError{
			Pos:     t.tokens[i].Start,
			End:     t.tokens[i].End,
			Code:    "reserved-cte-name",
			Message: fmt.Sprintf("CTE name %q conflicts with a reserved table name", cteName),
		}
	}

	// Allocate mangled name in reading order before recursing into the body.
	mangled := t.nextMangledCTEName()

	// Validate body with outer CTEs (not yet including cteName, disallowing
	// self-recursion and ensuring `WITH runs AS (SELECT * FROM runs)` remaps
	// the inner logical table `runs` to its tenant-scoped view).
	if err := t.parseQuery(k+1, closeIdx, ctes, false); err != nil {
		return 0, false, err
	}
	// Mangle every table CTE to a collision-free internal name so CTEs can
	// never shadow or resolve to physical tables at execution time.
	t.replacements[i] = mangled
	// ClickHouse CTE identifiers are case-sensitive.
	ctes[cteName] = cteEntry{
		origName:    cteName,
		mangledName: mangled,
		table:       renameLogicalTableColumns(t.lastDerivedTable, cteColAliases),
	}
	return closeIdx + 1, true, nil
}

var reservedPhysicalTableNames = map[string]bool{
	"run_trace_spans":             true,
	"open_runs":                   true,
	"open_runs_mv":                true,
	"open_runs_final_mv":          true,
	"runs_mv":                     true,
	"run_step_attempts":           true,
	"run_step_attempts_mv":        true,
	"run_steps":                   true,
	"run_steps_mv":                true,
	"run_extended_trace_spans":    true,
	"run_extended_trace_spans_mv": true,
	"event_runs_lookup":           true,
	"event_runs_lookup_mv":        true,
	"run_metadata":                true,
	"metadata_mv":                 true,
	"events_lookup":               true,
	"events_lookup_mv":            true,
	"goose_db_version":            true,
	"inngest_goose_db_version":    true,
}

func isReservedPhysicalTableName(name string) bool {
	lower := strings.ToLower(name)
	if reservedPhysicalTableNames[lower] {
		return true
	}
	return strings.HasPrefix(lower, "insights_")
}

// parseSelectBranch validates and rewrites a single SELECT ... branch.
func (t *transpiler) parseSelectBranch(start, end int, ctes map[string]cteEntry, isOuterLimitScope, trackOuterHints bool) error {
	// Locate top-level clause boundaries in [start, end).
	type clause struct {
		kind  string // SELECT, FROM, ARRAY_JOIN, PREWHERE, WHERE, GROUP, HAVING, WINDOW, QUALIFY, ORDER, LIMIT_BY, LIMIT, OFFSET
		start int
		end   int
	}

	var clauses []clause
	depth := 0
	curKind := "SELECT"
	curStart := start + 1 // right after SELECT

	flush := func(nextKind string, pos int) {
		clauses = append(clauses, clause{kind: curKind, start: curStart, end: pos})
		curKind = nextKind
	}

	for i := start + 1; i < end; i++ {
		tok := t.tokens[i]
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
		if tok.Kind != tokIdent {
			continue
		}

		// Ignore field accesses like `a.settings` or `a.format` or `AS format`.
		if i > start && (t.tokens[i-1].Kind == tokDot || t.tokens[i-1].isKeyword("AS")) {
			continue
		}

		kw := tok.upper()
		switch kw {
		case "SETTINGS":
			return &ValidationError{
				Pos:     tok.Start,
				End:     tok.End,
				Code:    "disallowed-clause",
				Message: "SETTINGS clause is not allowed",
			}
		case "FORMAT":
			if i+1 < end && t.tokens[i+1].Kind == tokLParen {
				// Let FROM format(...) / SELECT format(...) fall through to
				// table-function / function-allowlist validation for a clearer error.
				continue
			}
			return &ValidationError{
				Pos:     tok.Start,
				End:     tok.End,
				Code:    "disallowed-clause",
				Message: "FORMAT clause is not allowed",
			}
		case "INTO":
			return &ValidationError{
				Pos:     tok.Start,
				End:     tok.End,
				Code:    "disallowed-clause",
				Message: "INTO clause is not allowed",
			}
		case "OUTFILE":
			return &ValidationError{
				Pos:     tok.Start,
				End:     tok.End,
				Code:    "disallowed-clause",
				Message: "INTO OUTFILE is not allowed",
			}
		case "FROM":
			// Only transition to FROM when we haven't left SELECT yet.
			if curKind == "SELECT" {
				flush("FROM", i)
				curStart = i + 1
			} else {
				return &ValidationError{
					Pos:     tok.Start,
					End:     tok.End,
					Code:    "syntax-error",
					Message: "unexpected FROM clause",
				}
			}
		case "PREWHERE":
			return &ValidationError{
				Pos:     tok.Start,
				End:     tok.End,
				Code:    "disallowed-clause",
				Message: "PREWHERE is not supported; use WHERE",
			}
		case "WITH":
			if curKind == "ORDER" && i+1 < end && t.tokens[i+1].isKeyword("FILL") {
				return &ValidationError{
					Pos:     tok.Start,
					End:     t.tokens[i+1].End,
					Code:    "unsupported-feature",
					Message: "WITH FILL is not supported",
				}
			}
		case "FETCH":
			if curKind != "OFFSET" {
				return &ValidationError{
					Pos:     tok.Start,
					End:     tok.End,
					Code:    "syntax-error",
					Message: "FETCH is not supported without OFFSET; use LIMIT",
				}
			}
		case "WHERE":
			flush("WHERE", i)
			curStart = i + 1
		case "GROUP":
			if i+1 < end && t.tokens[i+1].isKeyword("BY") {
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
			if i+1 < end && t.tokens[i+1].isKeyword("BY") {
				flush("ORDER", i)
				curStart = i + 2
				i++
			}
		case "LIMIT":
			// Distinguish `LIMIT ... BY ...` from global `LIMIT ...`.
			if t.isLimitByClause(i+1, end) {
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

	// Process FROM first so we know the scope tables and ARRAY JOIN overlays when deriving SELECT hints.
	hs := &hintScope{
		tables:            make(map[string]logicalTable),
		arrayJoinCols:     make(map[string][]PathHint),
		arrayJoinDecoders: make(map[string]jsonDecodeKind),
	}
	var selectClause *clause

	for idx := range clauses {
		cl := &clauses[idx]
		if cl.kind == "SELECT" {
			selectClause = cl
		}
		if cl.kind == "FROM" {
			fromScope, err := t.parseFromClause(cl.start, cl.end, ctes)
			if err != nil {
				return err
			}
			for k, v := range fromScope.tables {
				hs.tables[k] = v
			}
			hs.order = append(hs.order, fromScope.order...)
			for k, v := range fromScope.arrayJoinCols {
				hs.arrayJoinCols[k] = v
			}
			for k, v := range fromScope.arrayJoinDecoders {
				hs.arrayJoinDecoders[k] = v
			}
		}
	}

	// Now validate all other clauses in order.
	for _, cl := range clauses {
		switch cl.kind {
		case "FROM":
			// Already parsed & validated above.
		case "SELECT":
			if err := t.validateSelectList(cl.start, cl.end, ctes); err != nil {
				return err
			}
		case "LIMIT":
			if err := t.validateLimitClause(cl.start, cl.end, isOuterLimitScope); err != nil {
				return err
			}
		case "OFFSET":
			if err := t.validateOffsetClause(cl.start, cl.end, isOuterLimitScope); err != nil {
				return err
			}
		case "PREWHERE", "WHERE", "GROUP", "HAVING", "WINDOW", "QUALIFY", "ORDER", "LIMIT_BY":
			if err := t.validateExprRange(cl.start, cl.end, ctes); err != nil {
				return err
			}
		}
	}

	if selectClause != nil {
		t.lastDerivedTable = t.deriveSelectTable(selectClause.start, selectClause.end, hs, trackOuterHints)
	} else {
		t.lastDerivedTable = logicalTable{}
	}

	return nil
}

// validateSelectList enforces a non-empty SELECT projection list, rejects
// SELECT TOP n, and validates all projection expressions and column transformers.
func (t *transpiler) validateSelectList(start, end int, ctes map[string]cteEntry) error {
	i := start
	if i < end && (t.tokens[i].isKeyword("DISTINCT") || t.tokens[i].isKeyword("ALL")) {
		i++
		if i < end && t.tokens[i].isKeyword("ON") && i+1 < end && t.tokens[i+1].Kind == tokLParen {
			closeIdx := t.matchParen[i+1]
			if err := t.validateExprRange(i+2, closeIdx, ctes); err != nil {
				return err
			}
			i = closeIdx + 1
		}
	}
	if i < end && t.tokens[i].isKeyword("TOP") {
		return &ValidationError{
			Pos:     t.tokens[i].Start,
			End:     t.tokens[i].End,
			Code:    "unsupported-feature",
			Message: "TOP is not supported; use LIMIT",
		}
	}
	if i >= end {
		pos := Position{}
		endPos := Position{}
		if start > 0 && start-1 < len(t.tokens) {
			pos = t.tokens[start-1].Start
			endPos = t.tokens[start-1].End
		}
		return &ValidationError{
			Pos:     pos,
			End:     endPos,
			Code:    "syntax-error",
			Message: "SELECT projection list cannot be empty",
		}
	}
	return t.validateExprRange(i, end, ctes)
}

func (t *transpiler) validateTrailingClauses(start, end int, ctes map[string]cteEntry, isOuterLimitScope bool) error {
	depth := 0
	limitIdx := -1
	offsetIdx := -1
	for i := start; i < end; i++ {
		tok := t.tokens[i]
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
		switch kw {
		case "SETTINGS", "FORMAT", "INTO", "OUTFILE":
			return &ValidationError{
				Pos:     tok.Start,
				End:     tok.End,
				Code:    "disallowed-clause",
				Message: fmt.Sprintf("%s clause is not allowed", kw),
			}
		case "FROM":
			return &ValidationError{
				Pos:     tok.Start,
				End:     tok.End,
				Code:    "syntax-error",
				Message: "unexpected FROM clause",
			}
		case "LIMIT":
			if !t.isLimitByClause(i+1, end) {
				limitIdx = i
			}
		case "OFFSET":
			if limitIdx < 0 && offsetIdx < 0 {
				offsetIdx = i
			}
		}
		if limitIdx >= 0 {
			break
		}
	}

	if limitIdx >= 0 {
		if err := t.validateExprRange(start, limitIdx, ctes); err != nil {
			return err
		}
		return t.validateLimitClause(limitIdx+1, end, isOuterLimitScope)
	}
	if offsetIdx >= 0 {
		if err := t.validateExprRange(start, offsetIdx, ctes); err != nil {
			return err
		}
		return t.validateOffsetClause(offsetIdx+1, end, isOuterLimitScope)
	}
	return t.validateExprRange(start, end, ctes)
}

func (t *transpiler) isLimitByClause(start, end int) bool {
	depth := 0
	for i := start; i < end; i++ {
		tok := t.tokens[i]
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

// validateLimitClause enforces non-negative integer limits and caps explicit
// outer LIMITs at t.maxLimit.
func (t *transpiler) validateLimitClause(start, end int, isOuter bool) error {
	if start >= end {
		return &ValidationError{
			Code:    "syntax-error",
			Message: "LIMIT requires a row count",
		}
	}

	// Reject any forbidden clause inside the tail of LIMIT.
	for k := start; k < end; k++ {
		if t.tokens[k].Kind == tokIdent {
			kw := t.tokens[k].upper()
			if kw == "SETTINGS" || kw == "FORMAT" || kw == "INTO" || kw == "OUTFILE" {
				return &ValidationError{
					Pos:     t.tokens[k].Start,
					End:     t.tokens[k].End,
					Code:    "disallowed-clause",
					Message: fmt.Sprintf("%s clause is not allowed", kw),
				}
			}
		}
	}

	// Supported forms:
	//   LIMIT <count> [OFFSET <offset>] [WITH TIES]
	//   LIMIT <offset>, <count> [WITH TIES]
	countIdx := start
	nextIdx := start + 1

	if start+2 < end && t.tokens[start+1].Kind == tokComma {
		// LIMIT offset, count
		if _, err := parseNonNegIntToken(t.tokens[start]); err != nil {
			return err
		}
		countIdx = start + 2
		nextIdx = start + 3
	}

	count, err := parseNonNegIntToken(t.tokens[countIdx])
	if err != nil {
		return err
	}

	// Validate optional OFFSET <n> and/or WITH TIES.
	// ClickHouse rejects ROW/ROWS after `LIMIT n OFFSET m` (those are only
	// accepted on standalone `OFFSET m ROWS`).
	k := nextIdx
	if k < end && t.tokens[k].isKeyword("OFFSET") {
		k++
		if k >= end {
			return &ValidationError{
				Pos:     t.tokens[k-1].Start,
				End:     t.tokens[k-1].End,
				Code:    "syntax-error",
				Message: "OFFSET requires a non-negative integer",
			}
		}
		if _, err := parseNonNegIntToken(t.tokens[k]); err != nil {
			return err
		}
		k++
	}
	hasWithTies := false
	if k+1 < end && t.tokens[k].isKeyword("WITH") && t.tokens[k+1].isKeyword("TIES") {
		hasWithTies = true
		k += 2
	}
	if k < end {
		return &ValidationError{
			Pos:     t.tokens[k].Start,
			End:     t.tokens[k].End,
			Code:    "syntax-error",
			Message: fmt.Sprintf("unexpected token %q in LIMIT clause", t.tokens[k].Raw),
		}
	}

	if isOuter {
		t.outerHasLimit = true
		t.outerHasWithTies = hasWithTies
		effectiveCount := count
		if count > int64(t.maxLimit) {
			t.replacements[countIdx] = strconv.Itoa(t.maxLimit)
			t.outerLimited = true
			effectiveCount = int64(t.maxLimit)
			t.diagnostics = append(t.diagnostics, Diagnostic{
				Start:    t.tokens[countIdx].Start,
				End:      t.tokens[countIdx].End,
				Severity: DiagnosticWarning,
				Code:     "limit-capped",
				Message:  fmt.Sprintf("LIMIT %d exceeds maximum of %d and was capped to %d", count, t.maxLimit, t.maxLimit),
			})
		}
		t.outerLimitCount = effectiveCount
	}

	return nil
}

// validateOffsetClause validates a standalone `OFFSET <n> [ROW|ROWS]` clause,
// with optional SQL-standard `FETCH {FIRST|NEXT} <m> {ROW|ROWS} {ONLY|WITH TIES}`.
func (t *transpiler) validateOffsetClause(start, end int, isOuter bool) error {
	if start >= end {
		return &ValidationError{
			Code:    "syntax-error",
			Message: "OFFSET requires a non-negative integer",
		}
	}

	// Reject any forbidden clause inside the tail of OFFSET.
	for k := start; k < end; k++ {
		if t.tokens[k].Kind == tokIdent {
			kw := t.tokens[k].upper()
			if kw == "SETTINGS" || kw == "FORMAT" || kw == "INTO" || kw == "OUTFILE" {
				return &ValidationError{
					Pos:     t.tokens[k].Start,
					End:     t.tokens[k].End,
					Code:    "disallowed-clause",
					Message: fmt.Sprintf("%s clause is not allowed", kw),
				}
			}
		}
	}

	if _, err := parseNonNegIntToken(t.tokens[start]); err != nil {
		return err
	}
	k := start + 1
	if k < end && (t.tokens[k].isKeyword("ROW") || t.tokens[k].isKeyword("ROWS")) {
		k++
	}

	// Optional FETCH {FIRST|NEXT} <count> {ROW|ROWS} {ONLY|WITH TIES}
	if k < end && t.tokens[k].isKeyword("FETCH") {
		k++
		if k < end && (t.tokens[k].isKeyword("FIRST") || t.tokens[k].isKeyword("NEXT")) {
			k++
		}
		if k >= end {
			return &ValidationError{
				Pos:     t.tokens[k-1].Start,
				End:     t.tokens[k-1].End,
				Code:    "syntax-error",
				Message: "FETCH requires a row count",
			}
		}
		countIdx := k
		count, err := parseNonNegIntToken(t.tokens[countIdx])
		if err != nil {
			return err
		}
		k++
		if k < end && (t.tokens[k].isKeyword("ROW") || t.tokens[k].isKeyword("ROWS")) {
			k++
		}
		hasWithTies := false
		if k < end && t.tokens[k].isKeyword("ONLY") {
			k++
		} else if k+1 < end && t.tokens[k].isKeyword("WITH") && t.tokens[k+1].isKeyword("TIES") {
			hasWithTies = true
			k += 2
		}
		if k < end {
			return &ValidationError{
				Pos:     t.tokens[k].Start,
				End:     t.tokens[k].End,
				Code:    "syntax-error",
				Message: fmt.Sprintf("unexpected token %q in FETCH clause", t.tokens[k].Raw),
			}
		}
		if isOuter {
			t.outerHasLimit = true
			t.outerHasWithTies = hasWithTies
			effectiveCount := count
			if count > int64(t.maxLimit) {
				t.replacements[countIdx] = strconv.Itoa(t.maxLimit)
				t.outerLimited = true
				effectiveCount = int64(t.maxLimit)
				t.diagnostics = append(t.diagnostics, Diagnostic{
					Start:    t.tokens[countIdx].Start,
					End:      t.tokens[countIdx].End,
					Severity: DiagnosticWarning,
					Code:     "limit-capped",
					Message:  fmt.Sprintf("FETCH %d exceeds maximum of %d and was capped to %d", count, t.maxLimit, t.maxLimit),
				})
			}
			t.outerLimitCount = effectiveCount
		}
		return nil
	}

	if k < end {
		return &ValidationError{
			Pos:     t.tokens[k].Start,
			End:     t.tokens[k].End,
			Code:    "syntax-error",
			Message: fmt.Sprintf("unexpected token %q in OFFSET clause", t.tokens[k].Raw),
		}
	}

	// ClickHouse rejects `OFFSET n [ROW|ROWS] LIMIT m`, so an outermost query
	// ending with OFFSET without a LIMIT/FETCH must be wrapped to apply the
	// default row cap.
	if isOuter {
		t.outerNeedsWrapForOffset = true
	}
	return nil
}

func parseNonNegIntToken(tok token) (int64, error) {
	if tok.Kind != tokNumber {
		return 0, &ValidationError{
			Pos:     tok.Start,
			End:     tok.End,
			Code:    "invalid-limit",
			Message: fmt.Sprintf("LIMIT/OFFSET must be a non-negative integer literal, got %q", tok.Raw),
		}
	}
	clean := strings.ReplaceAll(tok.Value, "_", "")
	v, err := strconv.ParseInt(clean, 10, 64)
	if err != nil || v < 0 {
		return 0, &ValidationError{
			Pos:     tok.Start,
			End:     tok.End,
			Code:    "invalid-limit",
			Message: fmt.Sprintf("LIMIT/OFFSET must be a non-negative integer literal, got %q", tok.Raw),
		}
	}
	return v, nil
}

// parseFromClause resolves every table reference in FROM / JOINs, handles
// ClickHouse ARRAY JOIN expressions, rejects database-qualified names and
// table functions, and rewrites logical tables to parameterized view calls.
func (t *transpiler) parseFromClause(start, end int, ctes map[string]cteEntry) (*hintScope, error) {
	hs := &hintScope{
		tables:            make(map[string]logicalTable),
		arrayJoinCols:     make(map[string][]PathHint),
		arrayJoinDecoders: make(map[string]jsonDecodeKind),
	}

	if start >= end {
		return hs, nil
	}

	i := start
	for i < end {
		// Parse one table factor.
		nextIdx, err := t.parseTableFactor(i, end, ctes, hs.tables, &hs.order)
		if err != nil {
			return nil, err
		}
		i = nextIdx

		// Parse zero or more JOIN / ARRAY JOIN / comma-join continuations.
		for i < end {
			tok := t.tokens[i]

			// Comma join: FROM a, b
			if tok.Kind == tokComma {
				i++
				break
			}

			// ClickHouse ARRAY JOIN / LEFT ARRAY JOIN / INNER ARRAY JOIN
			if isArrayJoinStart(t.tokens, i, end) {
				i = skipArrayJoinKeywords(t.tokens, i, end)
				// Expression list runs until the next JOIN / ARRAY JOIN / end at depth 0;
				// top-level commas separate parallel array expressions inside ARRAY JOIN.
				exprStart := i
				exprEnd := t.findNextFromBoundary(i, end, false)
				if err := t.validateExprRange(exprStart, exprEnd, ctes); err != nil {
					return nil, err
				}
				t.bindArrayJoinHints(exprStart, exprEnd, hs)
				i = exprEnd
				continue
			}

			// Regular JOIN ([GLOBAL] [ANY|ALL|ASOF] [INNER|LEFT|RIGHT|FULL|CROSS|PASTE] [OUTER|SEMI|ANTI] JOIN)
			if joinAfter, ok := matchJoinKeywords(t.tokens, i, end); ok {
				nextFactor, err := t.parseTableFactor(joinAfter, end, ctes, hs.tables, &hs.order)
				if err != nil {
					return nil, err
				}
				i = nextFactor

				// Optional ON <expr> or USING (<cols>)
				if i < end && t.tokens[i].isKeyword("ON") {
					onStart := i + 1
					onEnd := t.findNextFromBoundary(onStart, end, true)
					if err := t.validateExprRange(onStart, onEnd, ctes); err != nil {
						return nil, err
					}
					i = onEnd
				} else if i < end && t.tokens[i].isKeyword("USING") {
					usingStart := i + 1
					usingEnd := t.findNextFromBoundary(usingStart, end, true)
					if err := t.validateExprRange(usingStart, usingEnd, ctes); err != nil {
						return nil, err
					}
					i = usingEnd
				}
				continue
			}

			return nil, &ValidationError{
				Pos:     tok.Start,
				End:     tok.End,
				Code:    "syntax-error",
				Message: fmt.Sprintf("unexpected token %q in FROM clause", tok.Raw),
			}
		}
	}

	return hs, nil
}

func (t *transpiler) parseTableFactor(i, end int, ctes map[string]cteEntry, scope map[string]logicalTable, ordered *[]logicalTable) (int, error) {
	if i >= end {
		return 0, &ValidationError{
			Code:    "syntax-error",
			Message: "expected table name or subquery in FROM/JOIN clause",
		}
	}

	tok := t.tokens[i]

	// Parenthesized subquery or parenthesized join
	if tok.Kind == tokLParen {
		closeIdx := t.matchParen[i]
		if i+1 >= closeIdx {
			return 0, &ValidationError{
				Pos:     tok.Start,
				End:     t.tokens[closeIdx].End,
				Code:    "syntax-error",
				Message: "empty parentheses in FROM clause",
			}
		}
		inner := t.tokens[i+1]
		if inner.isKeyword("FROM") || isDisallowedStatementKeyword(inner.upper()) {
			return 0, &ValidationError{
				Pos:     inner.Start,
				End:     inner.End,
				Code:    "disallowed-statement",
				Message: fmt.Sprintf("%s is not allowed inside a FROM subquery", inner.upper()),
			}
		}
		if inner.isKeyword("SELECT") || inner.isKeyword("WITH") || inner.Kind == tokLParen {
			if err := t.parseQuery(i+1, closeIdx, ctes, false); err != nil {
				return 0, err
			}
			subDerived := t.lastDerivedTable
			next, alias := t.consumeTableSuffixesWithAlias(closeIdx+1, end)
			if len(subDerived.columnOrder) > 0 {
				if alias != "" {
					scope[strings.ToLower(alias)] = subDerived
				}
				*ordered = append(*ordered, subDerived)
			}
			return next, nil
		}
		subScope, err := t.parseFromClause(i+1, closeIdx, ctes)
		if err != nil {
			return 0, err
		}
		for k, v := range subScope.tables {
			scope[k] = v
		}
		*ordered = append(*ordered, subScope.order...)
		next := closeIdx + 1
		next = t.consumeTableSuffixes(next, end)
		return next, nil
	}

	if tok.Kind != tokIdent && tok.Kind != tokQuotedIdent {
		return 0, &ValidationError{
			Pos:     tok.Start,
			End:     tok.End,
			Code:    "invalid-table",
			Message: fmt.Sprintf("expected table name in FROM/JOIN clause, got %q", tok.Raw),
		}
	}

	// Reject database-qualified table names like `system.tables` or `inngest.runs`.
	if i+1 < end && t.tokens[i+1].Kind == tokDot {
		endPos := t.tokens[i+1].End
		qualName := tok.Value + "."
		if i+2 < end {
			endPos = t.tokens[i+2].End
			qualName += t.tokens[i+2].Value
		}
		return 0, &ValidationError{
			Pos:     tok.Start,
			End:     endPos,
			Code:    "invalid-table",
			Message: fmt.Sprintf("database-qualified table %q is not allowed; available tables: %s", qualName, availableTablesList),
		}
	}

	// Reject table function calls like `file(...)`, `url(...)`, `numbers(...)`, `insights_runs(...)`.
	if i+1 < end && t.tokens[i+1].Kind == tokLParen {
		return 0, &ValidationError{
			Pos:     tok.Start,
			End:     t.tokens[t.matchParen[i+1]].End,
			Code:    "disallowed-function",
			Message: fmt.Sprintf("table function %q is not allowed", tok.Value),
		}
	}

	// CTE reference — match case-sensitively to match ClickHouse identifier rules.
	if cte, ok := ctes[tok.Value]; ok {
		next := i + 1
		hasAlias := false
		aliasName := ""
		if next < end && t.tokens[next].isKeyword("AS") {
			if next+1 >= end || (t.tokens[next+1].Kind != tokIdent && t.tokens[next+1].Kind != tokQuotedIdent) {
				return 0, &ValidationError{
					Pos:     t.tokens[next].Start,
					End:     t.tokens[next].End,
					Code:    "syntax-error",
					Message: "expected alias after AS",
				}
			}
			hasAlias = true
			aliasName = strings.ToLower(t.tokens[next+1].Value)
			next += 2
		} else if next < end && isImplicitTableAlias(t.tokens, next, end) {
			hasAlias = true
			aliasName = strings.ToLower(t.tokens[next].Value)
			next++
		}
		next = t.consumeTableModifiers(next, end)

		if hasAlias {
			t.replacements[i] = cte.mangledName
			if len(cte.table.columnOrder) > 0 {
				scope[aliasName] = cte.table
				*ordered = append(*ordered, cte.table)
			}
		} else {
			t.replacements[i] = cte.mangledName + " AS " + tok.Raw
			if len(cte.table.columnOrder) > 0 {
				scope[strings.ToLower(tok.Value)] = cte.table
				*ordered = append(*ordered, cte.table)
			}
		}
		return next, nil
	}

	// Must be one of the 6 logical tables.
	lowerName := strings.ToLower(tok.Value)
	tbl, ok := logicalTables[lowerName]
	if !ok {
		return 0, &ValidationError{
			Pos:     tok.Start,
			End:     tok.End,
			Code:    "unknown-table",
			Message: fmt.Sprintf("unknown table %q; available tables: %s", tok.Value, availableTablesList),
		}
	}

	t.recordTable(tbl)
	*ordered = append(*ordered, tbl)

	// Check whether the user supplied an explicit or implicit table alias.
	next := i + 1
	hasAlias := false
	aliasName := tbl.name

	if next < end && t.tokens[next].isKeyword("AS") {
		if next+1 >= end || (t.tokens[next+1].Kind != tokIdent && t.tokens[next+1].Kind != tokQuotedIdent) {
			return 0, &ValidationError{
				Pos:     t.tokens[next].Start,
				End:     t.tokens[next].End,
				Code:    "syntax-error",
				Message: "expected alias after AS",
			}
		}
		hasAlias = true
		aliasName = strings.ToLower(t.tokens[next+1].Value)
		next += 2
	} else if next < end && isImplicitTableAlias(t.tokens, next, end) {
		hasAlias = true
		aliasName = strings.ToLower(t.tokens[next].Value)
		next++
	}

	// Consume optional FINAL / SAMPLE clauses if present after alias.
	next = t.consumeTableModifiers(next, end)

	scope[aliasName] = tbl
	scope[tbl.name] = tbl

	if hasAlias {
		t.replacements[i] = viewCallSQL(tbl)
	} else {
		t.replacements[i] = viewCallSQL(tbl) + " AS " + tbl.name
	}

	return next, nil
}

func (t *transpiler) consumeTableSuffixes(i, end int) int {
	next, _ := t.consumeTableSuffixesWithAlias(i, end)
	return next
}

func (t *transpiler) consumeTableSuffixesWithAlias(i, end int) (int, string) {
	alias := ""
	if i < end && t.tokens[i].isKeyword("AS") && i+1 < end && (t.tokens[i+1].Kind == tokIdent || t.tokens[i+1].Kind == tokQuotedIdent) {
		alias = t.tokens[i+1].Value
		i += 2
	} else if i < end && isImplicitTableAlias(t.tokens, i, end) {
		alias = t.tokens[i].Value
		i++
	}
	return t.consumeTableModifiers(i, end), alias
}

func (t *transpiler) consumeTableModifiers(i, end int) int {
	for i < end {
		if t.tokens[i].isKeyword("FINAL") {
			i++
			continue
		}
		if t.tokens[i].isKeyword("SAMPLE") {
			i++
			if i < end {
				i++ // sample ratio
			}
			if i < end && t.tokens[i].Raw == "/" && i+1 < end {
				i += 2
			}
			if i < end && t.tokens[i].isKeyword("OFFSET") && i+1 < end {
				i += 2
			}
			continue
		}
		break
	}
	return i
}

func (t *transpiler) findNextFromBoundary(start, end int, stopOnComma bool) int {
	depth := 0
	for i := start; i < end; i++ {
		tok := t.tokens[i]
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
		if isArrayJoinStart(t.tokens, i, end) {
			return i
		}
		if _, ok := matchJoinKeywords(t.tokens, i, end); ok {
			return i
		}
	}
	return end
}

func isArrayJoinStart(tokens []token, i, end int) bool {
	if i >= end || tokens[i].Kind != tokIdent {
		return false
	}
	kw := tokens[i].upper()
	if kw == "ARRAY" && i+1 < end && tokens[i+1].isKeyword("JOIN") {
		return true
	}
	if (kw == "LEFT" || kw == "INNER") && i+2 < end && tokens[i+1].isKeyword("ARRAY") && tokens[i+2].isKeyword("JOIN") {
		return true
	}
	return false
}

func skipArrayJoinKeywords(tokens []token, i, end int) int {
	if tokens[i].isKeyword("ARRAY") {
		return i + 2
	}
	return i + 3
}

var joinModifierKeywords = map[string]bool{
	"GLOBAL": true,
	"LOCAL":  true,
	"ANY":    true,
	"ALL":    true,
	"ASOF":   true,
	"INNER":  true,
	"LEFT":   true,
	"RIGHT":  true,
	"FULL":   true,
	"CROSS":  true,
	"OUTER":  true,
	"SEMI":   true,
	"ANTI":   true,
	"PASTE":  true,
}

// matchJoinKeywords checks whether tokens[i..] begins a JOIN clause (returning
// the token index immediately following JOIN).
func matchJoinKeywords(tokens []token, i, end int) (int, bool) {
	k := i
	for k < end && tokens[k].Kind == tokIdent {
		kw := tokens[k].upper()
		if kw == "JOIN" {
			return k + 1, true
		}
		if joinModifierKeywords[kw] {
			k++
			continue
		}
		break
	}
	return 0, false
}

func isImplicitTableAlias(tokens []token, i, end int) bool {
	tok := tokens[i]
	if tok.Kind == tokQuotedIdent {
		return true
	}
	if tok.Kind != tokIdent {
		return false
	}
	if isArrayJoinStart(tokens, i, end) {
		return false
	}
	if _, ok := matchJoinKeywords(tokens, i, end); ok {
		return false
	}
	switch tok.upper() {
	case "WHERE", "PREWHERE", "GROUP", "HAVING", "ORDER", "LIMIT", "OFFSET",
		"UNION", "INTERSECT", "EXCEPT", "ON", "USING", "WINDOW", "QUALIFY",
		"SETTINGS", "FORMAT", "INTO", "OUTFILE", "FINAL", "SAMPLE", "JOIN",
		"AS", "ARRAY":
		return false
	}
	return true
}

// validateExprRange validates every function call, nested subquery, cast type,
// column transformer, IN operand, and forbidden keyword inside an expression
// token range [start, end).
func (t *transpiler) validateExprRange(start, end int, ctes map[string]cteEntry) error {
	for i := start; i < end; i++ {
		tok := t.tokens[i]

		// ClickHouse ::Type cast operator — skip the type expression so
		// parameterized types like Nullable(String) or DateTime64(3) are not
		// misidentified as function calls.
		if tok.Kind == tokDoubleColon {
			next, err := t.skipTypeExpr(i+1, end)
			if err != nil {
				return err
			}
			i = next - 1
			continue
		}

		// Wildcard `*` / `t.*` followed by optional ClickHouse column
		// transformers (EXCEPT / REPLACE / APPLY).
		if tok.Kind == tokOperator && tok.Raw == "*" && t.isWildcardStar(i, start) {
			next, err := t.validateColumnTransformers(i+1, end, ctes)
			if err != nil {
				return err
			}
			i = next - 1
			continue
		}

		// Expression-position subquery: (SELECT ...), (WITH ...), or
		// parenthesized set-op ((SELECT ...) UNION ...). Reject FROM-first
		// subqueries and disallowed statements in parens.
		if tok.Kind == tokLParen {
			closeIdx := t.matchParen[i]
			if i+1 < closeIdx {
				inner := t.tokens[i+1]
				if inner.isKeyword("SELECT") || inner.isKeyword("WITH") {
					if err := t.parseQuery(i+1, closeIdx, ctes, false); err != nil {
						return err
					}
					i = closeIdx
					continue
				}
				if inner.isKeyword("FROM") || isDisallowedStatementKeyword(inner.upper()) {
					return &ValidationError{
						Pos:     inner.Start,
						End:     inner.End,
						Code:    "disallowed-statement",
						Message: fmt.Sprintf("%s is not allowed inside parenthesized expressions", inner.upper()),
					}
				}
				if inner.Kind == tokLParen && t.hasTopLevelSetOp(i+1, closeIdx) {
					if err := t.parseQuery(i+1, closeIdx, ctes, false); err != nil {
						return err
					}
					i = closeIdx
					continue
				}
			}
		}

		// Guard against forbidden clause keywords and unexpected SQL clauses
		// embedded anywhere in expression position.
		if tok.Kind == tokIdent && (i == start || (t.tokens[i-1].Kind != tokDot && !t.tokens[i-1].isKeyword("AS"))) {
			kw := tok.upper()
			switch kw {
			case "OUTFILE", "SETTINGS", "FORMAT":
				return &ValidationError{
					Pos:     tok.Start,
					End:     tok.End,
					Code:    "disallowed-clause",
					Message: fmt.Sprintf("%s is not allowed", kw),
				}
			case "INTO":
				if i+1 < end && (t.tokens[i+1].isKeyword("OUTFILE") || t.tokens[i+1].isKeyword("DUMPFILE") || t.tokens[i+1].isKeyword("TABLE")) {
					return &ValidationError{
						Pos:     tok.Start,
						End:     t.tokens[i+1].End,
						Code:    "disallowed-clause",
						Message: "INTO clause is not allowed",
					}
				}
			case "FROM", "SELECT", "EXCEPT", "APPLY":
				return &ValidationError{
					Pos:     tok.Start,
					End:     tok.End,
					Code:    "syntax-error",
					Message: fmt.Sprintf("unexpected %s keyword in expression", kw),
				}
			case "WITH":
				if i+1 < end && t.tokens[i+1].isKeyword("FILL") {
					return &ValidationError{
						Pos:     tok.Start,
						End:     t.tokens[i+1].End,
						Code:    "unsupported-feature",
						Message: "WITH FILL is not supported",
					}
				}
			case "CURRENT_USER", "USER", "SESSION_USER", "CURRENT_DATABASE", "CURRENT_SCHEMA",
				"CURRENT_ROLE", "CURRENT_ROLES", "ENABLED_ROLES", "DEFAULT_ROLES",
				"CURRENT_PROFILES", "ENABLED_PROFILES", "DEFAULT_PROFILES":
				if i+1 >= end || t.tokens[i+1].Kind != tokLParen {
					return &ValidationError{
						Pos:     tok.Start,
						End:     tok.End,
						Code:    "disallowed-function",
						Message: fmt.Sprintf("function %q is not allowed", tok.Value),
					}
				}
			case "IN":
				// Distinguish infix `x [GLOBAL] [NOT] IN <rhs>` from prefix function `in(lhs, rhs)`.
				if t.isInfixIn(i, start) {
					rhs := i + 1
					if rhs >= end {
						return &ValidationError{
							Pos:     tok.Start,
							End:     tok.End,
							Code:    "syntax-error",
							Message: "expected operand after IN",
						}
					}
					switch t.tokens[rhs].Kind {
					case tokLParen:
						closeIdx := t.matchParen[rhs]
						if err := t.validateInParenRHS(rhs, closeIdx, ctes); err != nil {
							return err
						}
						i = closeIdx
						continue
					case tokLBracket:
						closeIdx := t.matchParen[rhs]
						if err := t.validateExprRange(rhs+1, closeIdx, ctes); err != nil {
							return err
						}
						i = closeIdx
						continue
					case tokIdent:
						// Allow explicit tuple(...) constructor as an IN operand.
						if strings.EqualFold(t.tokens[rhs].Value, "tuple") && rhs+1 < end && t.tokens[rhs+1].Kind == tokLParen {
							closeIdx := t.matchParen[rhs+1]
							if err := t.validateExprRange(rhs+2, closeIdx, ctes); err != nil {
								return err
							}
							i = closeIdx
							continue
						}
						return &ValidationError{
							Pos:     t.tokens[rhs].Start,
							End:     t.tokens[rhs].End,
							Code:    "invalid-in-operand",
							Message: "IN operand must be a subquery, tuple (...), or array literal [...]",
						}
					default:
						return &ValidationError{
							Pos:     t.tokens[rhs].Start,
							End:     t.tokens[rhs].End,
							Code:    "invalid-in-operand",
							Message: "IN operand must be a subquery, tuple (...), or array literal [...]",
						}
					}
				}
				// Prefix function call `in(lhs, rhs)`
				if i+1 < end && t.tokens[i+1].Kind == tokLParen {
					closeIdx := t.matchParen[i+1]
					if err := t.validateInFunctionArgs(i+2, closeIdx, ctes); err != nil {
						return err
					}
					i = closeIdx
					continue
				}
				return &ValidationError{
					Pos:     tok.Start,
					End:     tok.End,
					Code:    "syntax-error",
					Message: "unexpected IN keyword",
				}
			}
		}

		// ClickHouse COLUMNS(...) matcher with optional column transformers.
		if tok.Kind == tokIdent && tok.upper() == "COLUMNS" && i+1 < end && t.tokens[i+1].Kind == tokLParen {
			if i > start && t.tokens[i-1].Kind == tokDot {
				return &ValidationError{
					Pos:     tok.Start,
					End:     tok.End,
					Code:    "disallowed-function",
					Message: fmt.Sprintf("qualified function call %q is not allowed", tok.Value),
				}
			}
			closeIdx := t.matchParen[i+1]
			if err := t.validateColumnsMatcher(i+2, closeIdx); err != nil {
				return err
			}
			next, err := t.validateColumnTransformers(closeIdx+1, end, ctes)
			if err != nil {
				return err
			}
			i = next - 1
			continue
		}

		// Function call detection: <ident>(...) or `<ident>`(...)
		if (tok.Kind == tokIdent || tok.Kind == tokQuotedIdent) && i+1 < end && t.tokens[i+1].Kind == tokLParen {
			// Reject qualified function calls like system.version().
			if i > start && t.tokens[i-1].Kind == tokDot {
				return &ValidationError{
					Pos:     tok.Start,
					End:     tok.End,
					Code:    "disallowed-function",
					Message: fmt.Sprintf("qualified function call %q is not allowed", tok.Value),
				}
			}

			// SQL keywords followed by '(' are syntactic constructs, not functions.
			if tok.Kind == tokIdent && isNonFunctionKeyword(tok.upper()) {
				continue
			}

			// Validate against ClickHouse function allowlist.
			if !IsAllowedFunction(tok.Value) {
				return &ValidationError{
					Pos:     tok.Start,
					End:     tok.End,
					Code:    "disallowed-function",
					Message: fmt.Sprintf("function %q is not allowed", tok.Value),
				}
			}

			closeIdx := t.matchParen[i+1]

			// Functional IN-family calls (`in`, `notIn`, `nullIn`, etc.) must
			// also enforce safe RHS operands so `in(0, system.one)` cannot bypass.
			if isInFamilyFunction(tok.Value) {
				if err := t.validateInFunctionArgs(i+2, closeIdx, ctes); err != nil {
					return err
				}
				i = closeIdx
				continue
			}

			// arrayReduce / arrayReduceInRanges resolve an aggregate function
			// dynamically from a string first argument; require a string literal
			// naming an allowed aggregate function.
			if tok.Value == "arrayReduce" || tok.Value == "arrayReduceInRanges" {
				if err := t.validateArrayReduceArgs(i+2, closeIdx, ctes); err != nil {
					return err
				}
				i = closeIdx
				continue
			}

			// Special handling for SQL keyword-argument forms that legitimately
			// embed `FROM` or `IN` inside their argument list:
			//   EXTRACT(part FROM expr)
			//   SUBSTRING(str FROM pos [FOR len]) / SUBSTR(str FROM pos [FOR len])
			//   TRIM([LEADING|TRAILING|BOTH] [chars] FROM str)
			//   POSITION(needle IN haystack)
			// Only take the keyword-argument path when there are NO top-level
			// commas; otherwise fall through to normal expression validation so
			// multi-argument calls like `position('1', 0 IN system.one ? '1' : '0')`
			// cannot smuggle an unvalidated `IN <table>` operand.
			if tok.Kind == tokIdent {
				switch tok.upper() {
				case "EXTRACT", "SUBSTRING", "SUBSTR", "TRIM", "TRIMLEFT", "TRIMRIGHT", "TRIMBOTH":
					if !t.hasTopLevelComma(i+2, closeIdx) {
						if fromIdx := t.findTopLevelKeyword(i+2, closeIdx, "FROM"); fromIdx >= 0 {
							if err := t.validateExprRange(i+2, fromIdx, ctes); err != nil {
								return err
							}
							if err := t.validateExprRange(fromIdx+1, closeIdx, ctes); err != nil {
								return err
							}
							i = closeIdx
							continue
						}
					}
				case "POSITION":
					if !t.hasTopLevelComma(i+2, closeIdx) {
						if inIdx := t.findTopLevelKeyword(i+2, closeIdx, "IN"); inIdx >= 0 {
							precededByInMod := inIdx > i+2 && (t.tokens[inIdx-1].isKeyword("NOT") || t.tokens[inIdx-1].isKeyword("GLOBAL"))
							hasSecondIn := t.findTopLevelKeyword(inIdx+1, closeIdx, "IN") >= 0
							if !precededByInMod && !hasSecondIn {
								if err := t.validateExprRange(i+2, inIdx, ctes); err != nil {
									return err
								}
								if err := t.validateExprRange(inIdx+1, closeIdx, ctes); err != nil {
									return err
								}
								i = closeIdx
								continue
							}
						}
					}
				case "CAST", "TRY_CAST":
					// Only take the type-skip path when there are NO top-level
					// commas inside CAST(...) and `AS <Type>` runs cleanly all
					// the way to the matching `)`. Otherwise (e.g. ClickHouse's
					// 2-arg `CAST(expr AS alias, type_expr)`), fall through so
					// every argument is validated as a normal SQL expression.
					if !t.hasTopLevelComma(i+2, closeIdx) {
						if asIdx := t.findTopLevelKeyword(i+2, closeIdx, "AS"); asIdx >= 0 {
							if err := t.validateExprRange(i+2, asIdx, ctes); err != nil {
								return err
							}
							next, err := t.skipTypeExpr(asIdx+1, closeIdx)
							if err != nil {
								return err
							}
							if next != closeIdx {
								return &ValidationError{
									Pos:     t.tokens[next].Start,
									End:     t.tokens[closeIdx-1].End,
									Code:    "syntax-error",
									Message: fmt.Sprintf("unexpected token %q after type in CAST", t.tokens[next].Raw),
								}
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

func (t *transpiler) isWildcardStar(i, start int) bool {
	if i == start {
		return true
	}
	prev := t.tokens[i-1]
	if prev.Kind == tokDot || prev.Kind == tokComma || prev.Kind == tokLParen || prev.Kind == tokLBracket {
		return true
	}
	if prev.isKeyword("DISTINCT") || prev.isKeyword("ALL") {
		return true
	}
	if prev.Kind == tokRParen {
		if openIdx, ok := t.openParen[i-1]; ok && openIdx >= start+2 &&
			t.tokens[openIdx-1].isKeyword("ON") && t.tokens[openIdx-2].isKeyword("DISTINCT") {
			return true
		}
	}
	return false
}

func (t *transpiler) validateColumnsMatcher(start, end int) error {
	if start >= end {
		return &ValidationError{
			Code:    "syntax-error",
			Message: "COLUMNS() requires a pattern or column list",
		}
	}
	// Single regex string literal: COLUMNS('^id')
	if start+1 == end && t.tokens[start].Kind == tokString {
		return nil
	}
	// Otherwise allow only plain comma-separated column identifiers: COLUMNS(a, b)
	return t.validatePlainIdentList(start, end, "COLUMNS")
}

func (t *transpiler) validateColumnTransformers(i, end int, ctes map[string]cteEntry) (int, error) {
	for i < end && t.tokens[i].Kind == tokIdent {
		kw := t.tokens[i].upper()
		switch kw {
		case "EXCEPT":
			kwTok := t.tokens[i]
			i++
			if i < end && t.tokens[i].isKeyword("STRICT") {
				i++
			}
			if i >= end {
				return 0, &ValidationError{
					Pos:     kwTok.Start,
					End:     kwTok.End,
					Code:    "syntax-error",
					Message: "EXCEPT column transformer requires column names",
				}
			}
			if t.tokens[i].Kind == tokLParen {
				closeIdx := t.matchParen[i]
				if err := t.validatePlainIdentList(i+1, closeIdx, "EXCEPT"); err != nil {
					return 0, err
				}
				i = closeIdx + 1
			} else {
				if !isPlainColumnIdent(t.tokens[i]) {
					return 0, &ValidationError{
						Pos:     t.tokens[i].Start,
						End:     t.tokens[i].End,
						Code:    "syntax-error",
						Message: fmt.Sprintf("EXCEPT column transformer expects a column identifier, got %q", t.tokens[i].Raw),
					}
				}
				i++
			}

		case "REPLACE":
			kwTok := t.tokens[i]
			i++
			if i < end && t.tokens[i].isKeyword("STRICT") {
				i++
			}
			if i >= end || t.tokens[i].Kind != tokLParen {
				return 0, &ValidationError{
					Pos:     kwTok.Start,
					End:     kwTok.End,
					Code:    "syntax-error",
					Message: "REPLACE column transformer requires parenthesized expressions",
				}
			}
			closeIdx := t.matchParen[i]
			items := t.splitTopLevelCommas(i+1, closeIdx)
			if len(items) == 0 {
				return 0, &ValidationError{
					Pos:     t.tokens[i].Start,
					End:     t.tokens[closeIdx].End,
					Code:    "syntax-error",
					Message: "REPLACE column transformer cannot be empty",
				}
			}
			for _, it := range items {
				asIdx := t.findLastTopLevelKeyword(it[0], it[1], "AS")
				if asIdx <= it[0] || asIdx+2 != it[1] || !isPlainColumnIdent(t.tokens[asIdx+1]) {
					return 0, &ValidationError{
						Pos:     t.tokens[it[0]].Start,
						End:     t.tokens[it[1]-1].End,
						Code:    "syntax-error",
						Message: "REPLACE column transformer items must have the form `<expr> AS <column>`",
					}
				}
				if err := t.validateExprRange(it[0], asIdx, ctes); err != nil {
					return 0, err
				}
			}
			i = closeIdx + 1

		case "APPLY":
			kwTok := t.tokens[i]
			i++
			if i >= end {
				return 0, &ValidationError{
					Pos:     kwTok.Start,
					End:     kwTok.End,
					Code:    "syntax-error",
					Message: "APPLY column transformer requires a function name or lambda",
				}
			}
			if t.tokens[i].Kind == tokLParen {
				closeIdx := t.matchParen[i]
				if i+1 >= closeIdx {
					return 0, &ValidationError{
						Pos:     t.tokens[i].Start,
						End:     t.tokens[closeIdx].End,
						Code:    "syntax-error",
						Message: "APPLY column transformer cannot be empty",
					}
				}
				if t.hasTopLevelArrow(i+1, closeIdx) {
					if err := t.validateExprRange(i+1, closeIdx, ctes); err != nil {
						return 0, err
					}
				} else {
					fnTok := t.tokens[i+1]
					if fnTok.Kind != tokIdent && fnTok.Kind != tokQuotedIdent {
						return 0, &ValidationError{
							Pos:     fnTok.Start,
							End:     fnTok.End,
							Code:    "syntax-error",
							Message: fmt.Sprintf("APPLY column transformer expects a function name or lambda, got %q", fnTok.Raw),
						}
					}
					if !IsAllowedFunction(fnTok.Value) {
						return 0, &ValidationError{
							Pos:     fnTok.Start,
							End:     fnTok.End,
							Code:    "disallowed-function",
							Message: fmt.Sprintf("function %q is not allowed", fnTok.Value),
						}
					}
					rem := i + 2
					if rem < closeIdx {
						// ClickHouse allows `APPLY (fn, 'alias_template')`.
						if rem+2 != closeIdx || t.tokens[rem].Kind != tokComma || t.tokens[rem+1].Kind != tokString {
							return 0, &ValidationError{
								Pos:     t.tokens[rem].Start,
								End:     t.tokens[closeIdx-1].End,
								Code:    "syntax-error",
								Message: "invalid APPLY column transformer arguments",
							}
						}
					}
				}
				i = closeIdx + 1
			} else {
				fnTok := t.tokens[i]
				if fnTok.Kind != tokIdent && fnTok.Kind != tokQuotedIdent {
					return 0, &ValidationError{
						Pos:     fnTok.Start,
						End:     fnTok.End,
						Code:    "syntax-error",
						Message: fmt.Sprintf("APPLY column transformer expects a function name, got %q", fnTok.Raw),
					}
				}
				if i+1 < end && t.tokens[i+1].Kind == tokDot {
					return 0, &ValidationError{
						Pos:     fnTok.Start,
						End:     t.tokens[i+1].End,
						Code:    "disallowed-function",
						Message: fmt.Sprintf("qualified function call %q is not allowed", fnTok.Value),
					}
				}
				if !IsAllowedFunction(fnTok.Value) {
					return 0, &ValidationError{
						Pos:     fnTok.Start,
						End:     fnTok.End,
						Code:    "disallowed-function",
						Message: fmt.Sprintf("function %q is not allowed", fnTok.Value),
					}
				}
				i++
			}

		default:
			return i, nil
		}
	}
	return i, nil
}

func (t *transpiler) validatePlainIdentList(start, end int, ctxName string) error {
	if start >= end {
		return &ValidationError{
			Code:    "syntax-error",
			Message: fmt.Sprintf("%s list cannot be empty", ctxName),
		}
	}
	expectIdent := true
	for k := start; k < end; k++ {
		tok := t.tokens[k]
		if expectIdent {
			if !isPlainColumnIdent(tok) {
				return &ValidationError{
					Pos:     tok.Start,
					End:     tok.End,
					Code:    "syntax-error",
					Message: fmt.Sprintf("%s expects plain column identifiers, got %q", ctxName, tok.Raw),
				}
			}
			expectIdent = false
		} else {
			if tok.Kind != tokComma {
				return &ValidationError{
					Pos:     tok.Start,
					End:     tok.End,
					Code:    "syntax-error",
					Message: fmt.Sprintf("expected ',' in %s list, got %q", ctxName, tok.Raw),
				}
			}
			expectIdent = true
		}
	}
	if expectIdent {
		tok := t.tokens[end-1]
		return &ValidationError{
			Pos:     tok.Start,
			End:     tok.End,
			Code:    "syntax-error",
			Message: fmt.Sprintf("trailing comma in %s list", ctxName),
		}
	}
	return nil
}

func isPlainColumnIdent(tok token) bool {
	if tok.Kind == tokQuotedIdent {
		return true
	}
	if tok.Kind != tokIdent {
		return false
	}
	kw := tok.upper()
	if isDisallowedStatementKeyword(kw) {
		return false
	}
	switch kw {
	case "SELECT", "FROM", "WITH", "WHERE", "PREWHERE", "GROUP", "HAVING",
		"ORDER", "LIMIT", "OFFSET", "UNION", "INTERSECT", "EXCEPT",
		"SETTINGS", "FORMAT", "INTO", "OUTFILE":
		return false
	}
	return true
}

func (t *transpiler) isInfixIn(i, start int) bool {
	p := i - 1
	if p >= start && t.tokens[p].isKeyword("NOT") {
		p--
	}
	if p >= start && t.tokens[p].isKeyword("GLOBAL") {
		p--
	}
	if p < start {
		return false
	}
	prev := t.tokens[p]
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

func (t *transpiler) validateInParenRHS(openIdx, closeIdx int, ctes map[string]cteEntry) error {
	s, e := openIdx+1, closeIdx
	// Unwrap redundant nested parens such as `IN ((system.one))`.
	for s < e && t.tokens[s].Kind == tokLParen && t.matchParen[s] == e-1 {
		s++
		e--
	}
	if s >= e {
		return &ValidationError{
			Pos:     t.tokens[openIdx].Start,
			End:     t.tokens[closeIdx].End,
			Code:    "syntax-error",
			Message: "empty IN list",
		}
	}
	first := t.tokens[s]
	if first.isKeyword("SELECT") || first.isKeyword("WITH") {
		return t.parseQuery(s, e, ctes, false)
	}
	if first.isKeyword("FROM") || isDisallowedStatementKeyword(first.upper()) {
		return &ValidationError{
			Pos:     first.Start,
			End:     first.End,
			Code:    "disallowed-statement",
			Message: fmt.Sprintf("%s is not allowed inside IN (...)", first.upper()),
		}
	}
	if first.Kind == tokLParen && t.hasTopLevelSetOp(s, e) {
		return t.parseQuery(s, e, ctes, false)
	}
	// ClickHouse treats a single bare or dot-qualified identifier (including
	// with an `AS alias`, e.g. ``(`system`.`one` AS x)``) inside `IN (...)` as
	// a table reference fallback. Reject top-level `AS` aliases and bare/dotted
	// identifiers so table membership oracles cannot bypass.
	if asIdx := t.findTopLevelKeyword(s, e, "AS"); asIdx >= 0 {
		return &ValidationError{
			Pos:     t.tokens[asIdx].Start,
			End:     t.tokens[asIdx].End,
			Code:    "invalid-in-operand",
			Message: "alias is not allowed inside IN (...); use a subquery, tuple, or array literal",
		}
	}
	if !t.hasTopLevelComma(s, e) && isBareOrQualifiedIdent(t.tokens, s, e) {
		return &ValidationError{
			Pos:     t.tokens[s].Start,
			End:     t.tokens[e-1].End,
			Code:    "invalid-in-operand",
			Message: "table identifier is not allowed as IN operand; use a subquery, tuple, or array literal",
		}
	}
	return t.validateExprRange(s, e, ctes)
}

func (t *transpiler) validateInFunctionArgs(start, end int, ctes map[string]cteEntry) error {
	args := t.splitTopLevelCommas(start, end)
	if len(args) != 2 {
		pos := Position{}
		endPos := Position{}
		if start < end {
			pos = t.tokens[start].Start
			endPos = t.tokens[end-1].End
		} else if start > 0 && start-1 < len(t.tokens) {
			pos = t.tokens[start-1].Start
			endPos = t.tokens[start-1].End
		}
		return &ValidationError{
			Pos:     pos,
			End:     endPos,
			Code:    "syntax-error",
			Message: "in() requires exactly 2 arguments",
		}
	}
	if err := t.validateExprRange(args[0][0], args[0][1], ctes); err != nil {
		return err
	}
	rhsStart, rhsEnd := args[1][0], args[1][1]
	if rhsStart >= rhsEnd {
		return &ValidationError{
			Code:    "syntax-error",
			Message: "expected second argument to in()",
		}
	}
	switch t.tokens[rhsStart].Kind {
	case tokLParen:
		if t.matchParen[rhsStart] == rhsEnd-1 {
			return t.validateInParenRHS(rhsStart, rhsEnd-1, ctes)
		}
	case tokLBracket:
		if t.matchParen[rhsStart] == rhsEnd-1 {
			return t.validateExprRange(rhsStart+1, rhsEnd-1, ctes)
		}
	case tokIdent:
		if strings.EqualFold(t.tokens[rhsStart].Value, "tuple") && rhsStart+1 < rhsEnd && t.tokens[rhsStart+1].Kind == tokLParen && t.matchParen[rhsStart+1] == rhsEnd-1 {
			return t.validateExprRange(rhsStart+2, rhsEnd-1, ctes)
		}
	}
	return &ValidationError{
		Pos:     t.tokens[rhsStart].Start,
		End:     t.tokens[rhsEnd-1].End,
		Code:    "invalid-in-operand",
		Message: "IN operand must be a subquery, tuple (...), or array literal [...]",
	}
}

func (t *transpiler) validateArrayReduceArgs(start, end int, ctes map[string]cteEntry) error {
	args := t.splitTopLevelCommas(start, end)
	if len(args) < 2 {
		pos := Position{}
		endPos := Position{}
		if start < end {
			pos = t.tokens[start].Start
			endPos = t.tokens[end-1].End
		} else if start > 0 && start-1 < len(t.tokens) {
			pos = t.tokens[start-1].Start
			endPos = t.tokens[start-1].End
		}
		return &ValidationError{
			Pos:     pos,
			End:     endPos,
			Code:    "syntax-error",
			Message: "arrayReduce requires an aggregate function name string and at least one array argument",
		}
	}
	first := args[0]
	if first[1]-first[0] != 1 || t.tokens[first[0]].Kind != tokString {
		return &ValidationError{
			Pos:     t.tokens[first[0]].Start,
			End:     t.tokens[first[1]-1].End,
			Code:    "disallowed-function",
			Message: "arrayReduce first argument must be a string literal naming an allowed aggregate function",
		}
	}
	aggSpec := unquoteSQLString(t.tokens[first[0]].Value)
	aggName, ok := parseArrayReduceAggName(aggSpec)
	if !ok || !isAllowedAggregateFunction(aggName) {
		return &ValidationError{
			Pos:     t.tokens[first[0]].Start,
			End:     t.tokens[first[0]].End,
			Code:    "disallowed-function",
			Message: fmt.Sprintf("aggregate function %q is not allowed in arrayReduce", aggSpec),
		}
	}
	for _, a := range args[1:] {
		if err := t.validateExprRange(a[0], a[1], ctes); err != nil {
			return err
		}
	}
	return nil
}

// parseArrayReduceAggName extracts the base aggregate function name from an
// arrayReduce specification such as "sum", "sumIf", or "quantile(0.95)".
func parseArrayReduceAggName(spec string) (string, bool) {
	s := strings.TrimSpace(spec)
	if s == "" {
		return "", false
	}
	name := s
	if openIdx := strings.IndexByte(s, '('); openIdx >= 0 {
		if !strings.HasSuffix(s, ")") {
			return "", false
		}
		name = strings.TrimSpace(s[:openIdx])
	}
	if name == "" {
		return "", false
	}
	if !isIdentStart(name[0]) {
		return "", false
	}
	for i := 1; i < len(name); i++ {
		if !isIdentPart(name[i]) {
			return "", false
		}
	}
	return name, true
}

func isInFamilyFunction(name string) bool {
	switch strings.ToLower(name) {
	case "in", "notin", "nullin",
		"globalin", "globalnotin", "globalnullin",
		"inignoreset", "notinignoreset", "nullinignoreset",
		"globalinignoreset", "globalnotinignoreset", "globalnullinignoreset":
		return true
	}
	return false
}

func isBareOrQualifiedIdent(tokens []token, start, end int) bool {
	if start >= end {
		return false
	}
	expectIdent := true
	for k := start; k < end; k++ {
		if expectIdent {
			if tokens[k].Kind != tokIdent && tokens[k].Kind != tokQuotedIdent {
				return false
			}
			expectIdent = false
		} else {
			if tokens[k].Kind != tokDot {
				return false
			}
			expectIdent = true
		}
	}
	return !expectIdent
}

func (t *transpiler) splitTopLevelCommas(start, end int) [][2]int {
	var out [][2]int
	depth := 0
	itemStart := start
	for i := start; i < end; i++ {
		switch t.tokens[i].Kind {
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

func (t *transpiler) hasTopLevelComma(start, end int) bool {
	depth := 0
	for i := start; i < end; i++ {
		switch t.tokens[i].Kind {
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

func (t *transpiler) hasTopLevelArrow(start, end int) bool {
	depth := 0
	for i := start; i < end; i++ {
		switch t.tokens[i].Kind {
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

func (t *transpiler) hasTopLevelSetOp(start, end int) bool {
	depth := 0
	for i := start; i < end; i++ {
		switch t.tokens[i].Kind {
		case tokLParen, tokLBracket:
			depth++
		case tokRParen, tokRBracket:
			depth--
		default:
			if depth == 0 && t.tokens[i].Kind == tokIdent {
				kw := t.tokens[i].upper()
				if kw == "UNION" || kw == "INTERSECT" || (kw == "EXCEPT" && !t.isColumnTransformerExcept(i, start)) {
					return true
				}
			}
		}
	}
	return false
}

func (t *transpiler) findTopLevelKeyword(start, end int, kw string) int {
	depth := 0
	for i := start; i < end; i++ {
		switch t.tokens[i].Kind {
		case tokLParen, tokLBracket:
			depth++
		case tokRParen, tokRBracket:
			depth--
		default:
			if depth == 0 && t.tokens[i].isKeyword(kw) {
				return i
			}
		}
	}
	return -1
}

func (t *transpiler) findLastTopLevelKeyword(start, end int, kw string) int {
	depth := 0
	found := -1
	for i := start; i < end; i++ {
		switch t.tokens[i].Kind {
		case tokLParen, tokLBracket:
			depth++
		case tokRParen, tokRBracket:
			depth--
		default:
			if depth == 0 && t.tokens[i].isKeyword(kw) {
				found = i
			}
		}
	}
	return found
}

// skipTypeExpr skips a ClickHouse type expression such as `Nullable(DateTime64(3))`,
// `Map(String, Array(Int64))`, `Decimal(18, 4)`, `JSON(max_dynamic_paths = 64)`,
// or `UNSIGNED BIG INT`, returning the token index right after the type.
func (t *transpiler) skipTypeExpr(start, end int) (int, error) {
	if start >= end {
		return start, &ValidationError{
			Code:    "syntax-error",
			Message: "expected type name",
		}
	}
	tok := t.tokens[start]
	if tok.Kind != tokIdent && tok.Kind != tokQuotedIdent {
		return start, &ValidationError{
			Pos:     tok.Start,
			End:     tok.End,
			Code:    "syntax-error",
			Message: fmt.Sprintf("expected type name, got %q", tok.Raw),
		}
	}
	if tok.Kind == tokIdent && (tok.isKeyword("SELECT") || tok.isKeyword("FROM") || tok.isKeyword("WITH") || isDisallowedStatementKeyword(tok.upper())) {
		return start, &ValidationError{
			Pos:     tok.Start,
			End:     tok.End,
			Code:    "syntax-error",
			Message: fmt.Sprintf("unexpected keyword %q in type expression", tok.Raw),
		}
	}
	i := start + 1
	// Handle multi-word SQL type aliases like DOUBLE PRECISION, UNSIGNED INT, CHARACTER VARYING.
	for i < end && t.tokens[i].Kind == tokIdent {
		switch t.tokens[i].upper() {
		case "PRECISION", "VARYING", "INT", "INTEGER", "ZONE", "TIME", "WITH", "WITHOUT", "SIGNED", "UNSIGNED", "CHAR", "CHARACTER":
			i++
			continue
		}
		break
	}
	// Parameterized type arguments, e.g. Nullable(DateTime64(3)) or Map(String, String).
	if i < end && t.tokens[i].Kind == tokLParen {
		closeIdx := t.matchParen[i]
		// Ensure no subquery or statement keyword is smuggled inside a type argument list.
		for k := i + 1; k < closeIdx; k++ {
			if t.tokens[k].Kind == tokIdent {
				kw := t.tokens[k].upper()
				if kw == "SELECT" || kw == "WITH" || kw == "FROM" ||
					kw == "UNION" || kw == "INTERSECT" || kw == "EXCEPT" ||
					kw == "SETTINGS" || kw == "FORMAT" || kw == "INTO" || kw == "OUTFILE" ||
					isDisallowedStatementKeyword(kw) {
					return 0, &ValidationError{
						Pos:     t.tokens[k].Start,
						End:     t.tokens[k].End,
						Code:    "syntax-error",
						Message: "unexpected subquery or keyword inside type expression",
					}
				}
			}
		}
		i = closeIdx + 1
	}
	return i, nil
}

func isDisallowedStatementKeyword(kw string) bool {
	switch kw {
	case "INSERT", "ALTER", "DROP", "CREATE", "TRUNCATE", "ATTACH", "DETACH",
		"EXCHANGE", "RENAME", "SYSTEM", "KILL", "GRANT", "REVOKE", "SET", "USE",
		"OPTIMIZE", "EXPLAIN", "DELETE", "UPDATE", "MERGE", "SHOW", "DESCRIBE",
		"DESC", "CHECK", "WATCH", "BACKUP", "RESTORE", "MOVE", "UNDROP", "BEGIN",
		"COMMIT", "ROLLBACK", "VALUES":
		return true
	}
	return false
}

func isNonFunctionKeyword(kw string) bool {
	switch kw {
	case "IN", "EXISTS", "AND", "OR", "NOT", "XOR",
		"WHEN", "THEN", "ELSE", "CASE",
		"OVER", "FILTER", "ON", "USING", "BETWEEN",
		"LIKE", "ILIKE", "AS", "IS",
		"DISTINCT", "ALL", "BY", "HAVING", "WHERE", "PREWHERE",
		"SELECT", "FROM", "JOIN", "INTERVAL", "GLOBAL", "SOME",
		"PARTITION", "ORDER", "GROUP", "QUALIFY", "WINDOW", "WITH",
		"UNION", "INTERSECT", "EXCEPT", "VALUES":
		return true
	}
	return false
}
