// pkg/duckdb/parser/write.go
package parser

import (
	"errors"
	"fmt"
	"io"
	"strings"
)

// Write renders n back into DuckDB SQL text, writing it to w. It
// reconstructs syntax from the AST's semantic fields, not by slicing the
// original source via Pos()/End() (baseExpr's doc comment reserves those
// spans for diagnostics), so the output need not match the original
// spelling — whitespace, keyword casing, redundant parens, LIMIT/OFFSET vs
// FETCH, a PIVOT statement vs. its table-suffix form — but it is always a
// semantically equivalent DuckDB SELECT statement for any AST this
// package's own parser produced. It returns the first error w returned, if
// any; every other write is skipped once one occurs. An AST it can't render
// (a hand-built or mutated one with a nil or unknown node, an empty
// operator, ...) is also returned as an error, never a panic — w may
// then hold partial output, which must not be used.
func Write(w io.Writer, n Node) (err error) {
	defer func() {
		if r := recover(); r != nil {
			msg := fmt.Sprint(r)
			if !strings.HasPrefix(msg, errPrefix) {
				msg = errPrefix + "Write: " + msg
			}
			err = errors.New(msg)
		}
	}()
	sw := &sqlWriter{w: w}
	sw.node(n)
	return sw.err
}

// String renders n back into DuckDB SQL text and returns it directly. It
// panics if n can't be rendered (see Write) rather than return partial SQL;
// use Write to get that as an error instead.
func String(n Node) string {
	var sb strings.Builder
	if err := Write(&sb, n); err != nil { // strings.Builder itself never fails
		panic(err.Error())
	}
	return sb.String()
}

type sqlWriter struct {
	w   io.Writer
	err error
}

func (sw *sqlWriter) str(s string) {
	if sw.err != nil || s == "" {
		return
	}
	_, sw.err = io.WriteString(sw.w, s)
}

// sep writes s before every element after the first — call with the loop
// index before writing element i.
func (sw *sqlWriter) sep(i int, s string) {
	if i > 0 {
		sw.str(s)
	}
}

// --- precedence: the 17-level chain from adaptExpression's "root to leaf"
// comment in adapter_expr.go, loosest (1) to tightest (17). Needed to
// re-insert parens around a subexpression whenever printing it flat would
// change how it reparses — grouping parens are transparent in this
// package's AST (see adaptSingleExpression's ParensExpression case), so
// this is the only mechanism that keeps Write's output semantically
// equivalent to the source it came from. ---

const (
	precLambdaArrow = iota + 1
	precOr
	precAnd
	precNot
	precIs
	precDistinctFrom
	precComparison
	precBetweenInLike
	precOther
	precBitwise
	precAdditive
	precMultiplicative
	precExponent
	precCollate
	precAtTimeZone
	precPrefix
	precAtom
)

func prec(e Expr) int {
	switch v := e.(type) {
	case *LambdaExpr:
		return precLambdaArrow
	case *BinaryExpr:
		return binaryPrec(v.Op)
	case *QuantifiedExpr:
		return precOther
	case *UnaryExpr:
		switch {
		case v.Postfix:
			return precAtom
		case v.Op == "NOT":
			return precNot
		default:
			return precPrefix
		}
	case *IsExpr, *NullTest:
		return precIs
	case *DistinctFromExpr:
		return precDistinctFrom
	case *BetweenExpr, *InExpr, *LikeExpr:
		return precBetweenInLike
	default:
		return precAtom
	}
}

// binaryPrec maps a BinaryExpr.Op string to its precedence level. AND/OR
// and the AT TIME ZONE operator are BinaryExpr too (foldBinaryLevel builds
// every one of these 9 levels the same way — see adapter_expr.go) even
// though they read like keywords, not symbols. Any operator text this
// switch doesn't recognize (a custom NamedOtherOperator, OPERATOR(...),
// ...) falls through to precOther, which
// matches where OtherOperatorExpression sits in the grammar regardless of
// the specific operator spelling.
func binaryPrec(op string) int {
	switch op {
	case "->":
		return precLambdaArrow
	case "OR":
		return precOr
	case "AND":
		return precAnd
	case "=", "==", "!=", "<>", "<", ">", "<=", ">=":
		return precComparison
	case "&", "|", "<<", ">>":
		return precBitwise
	case "+", "-":
		return precAdditive
	case "*", "/", "//", "%":
		return precMultiplicative
	case "^", "**":
		return precExponent
	case "COLLATE":
		return precCollate
	case "AT TIME ZONE":
		return precAtTimeZone
	default:
		return precOther
	}
}

// endsInEscape reports whether e, printed flat, ends in a LIKE's ESCAPE
// operand. EscapeClause takes a whole ComparisonExpression, so a comparison
// printed after it would join the escape: `(a LIKE b ESCAPE c) = d` printed
// flat reparses as `a LIKE b ESCAPE (c = d)`. Only a comparison's own right
// operand can be a flat LikeExpr (every tighter operator parenthesizes
// one), so that's the only spine to follow.
func endsInEscape(e Expr) bool {
	switch v := e.(type) {
	case *LikeExpr:
		return v.Escape != nil
	case *BinaryExpr:
		if binaryPrec(v.Op) == precComparison && prec(v.Right) > precComparison {
			return endsInEscape(v.Right)
		}
	}
	return false
}

// exprAtLeast prints e, parenthesizing it if its precedence is lower than
// minPrec — i.e. if printing it flat at this position would reparse with
// different grouping than the tree actually has.
func (sw *sqlWriter) exprAtLeast(e Expr, minPrec int) {
	if prec(e) < minPrec {
		sw.str("(")
		sw.exprTop(e)
		sw.str(")")
		return
	}
	sw.exprTop(e)
}

func (sw *sqlWriter) exprListTop(es []Expr) {
	for i, e := range es {
		sw.sep(i, ", ")
		sw.exprTop(e)
	}
}

// --- identifiers ---

func isSimpleIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		letter := c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		digit := c >= '0' && c <= '9'
		if i == 0 {
			if !letter {
				return false
			}
			continue
		}
		if !letter && !digit {
			return false
		}
	}
	return true
}

// writeIdentPart quotes s with DuckDB's double-quote identifier syntax
// unless it's already a plain, unquotable-collision-free identifier. This
// package's adapter decodes a quoted identifier's escapes away (see
// primitives.go's scanQuotedIdentifier), so whether the source quoted a
// given name isn't preserved — this always re-quotes when the plain form
// wouldn't parse back to the same identifier, including a name that
// collides with a non-unreserved keyword (`"group"`, `"order"`).
func writeIdentPart(sw *sqlWriter, s string) {
	if isSimpleIdent(s) && !isNonIdentKeyword(s) {
		sw.str(s)
		return
	}
	sw.str(`"`)
	sw.str(strings.ReplaceAll(s, `"`, `""`))
	sw.str(`"`)
}

func writeDottedName(sw *sqlWriter, parts []string) {
	for i, p := range parts {
		sw.sep(i, ".")
		writeIdentPart(sw, p)
	}
}

// writeNameList prints a single bare identifier, or a parenthesized,
// comma-separated list when there's more than one — the shape UNPIVOT's
// header/name lists use (see UnpivotHeader in expression.gram).
func writeNameList(sw *sqlWriter, names []string) {
	if len(names) == 1 {
		writeIdentPart(sw, names[0])
		return
	}
	sw.str("(")
	for i, n := range names {
		sw.sep(i, ", ")
		writeIdentPart(sw, n)
	}
	sw.str(")")
}

func startsWithLetter(s string) bool {
	if s == "" {
		return false
	}
	c := s[0]
	return c == '_' || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}

// --- node dispatch ---

func (sw *sqlWriter) node(n Node) {
	// Concrete cases must come first: SelectStatement, FromClause, and the
	// other clause types below all embed baseExpr too (for Pos()/End()), so
	// they satisfy Expr just as much as an actual expression node does —
	// the broad Expr/TableRef/GroupByItem cases would otherwise shadow them.
	switch v := n.(type) {
	case *SelectStatement:
		sw.selectStatement(v)
	case *FromClause:
		sw.fromClause(v)
	case *WithClause:
		sw.withClause(v)
	case *CTE:
		sw.cte(v)
	case *WindowDef:
		sw.windowDef(v)
	case *OrderByClause:
		sw.orderByClause(v)
	case *OrderByItem:
		sw.exprTop(v.X)
		sw.orderBySuffix(v)
	case *GroupByClause:
		sw.groupByClause(v)
	case *DistinctClause:
		sw.distinctClause(v)
	case *LimitClause:
		sw.limitClause(v)
	case *SelectItem:
		sw.selectItem(v)
	case *PivotColumn:
		sw.pivotColumn(v)
	case *FrameClause:
		sw.frameClause(v)
	case *FrameBound:
		sw.frameBound(v)
	case *TypeName:
		sw.typeName(v)
	case *TypeField:
		sw.typeField(v)
	case TableRef:
		// Ahead of Expr, which every TableRef also satisfies (baseExpr).
		sw.tableRef(v)
	case Expr:
		sw.exprTop(v)
	case GroupByItem:
		sw.groupByItem(v)
	default:
		panic(fmt.Sprintf("duckdb/parser: Write: unhandled Node %T", n))
	}
}

// --- expressions ---

func (sw *sqlWriter) exprTop(e Expr) {
	switch v := e.(type) {
	case *Ident:
		writeDottedName(sw, v.Parts)
	case *Literal:
		sw.literal(v)
	case *Parameter:
		sw.parameter(v)
	case *BinaryExpr:
		requireOp(v.Op)
		p := binaryPrec(v.Op)
		if p == precComparison && endsInEscape(v.Left) {
			sw.str("(")
			sw.exprTop(v.Left)
			sw.str(")")
		} else {
			sw.exprAtLeast(v.Left, p)
		}
		sw.str(" ")
		sw.str(v.Op)
		sw.str(" ")
		sw.exprAtLeast(v.Right, p+1)
	case *QuantifiedExpr:
		requireOp(v.Op)
		requireOp(v.Quantifier)
		sw.exprAtLeast(v.Left, precOther)
		sw.str(" ")
		sw.str(v.Op)
		sw.str(" ")
		sw.str(v.Quantifier)
		sw.str(" ")
		// The grammar accepts any BitwiseExpression here, so parenthesize
		// the operand to keep its extent unambiguous (`ANY (...)`). A plain
		// or NOT subquery already brings its own parens and is kept bare,
		// since `ANY (NOT EXISTS (...))` would reparse as a NOT over the
		// EXISTS rather than one SubqueryExpr. An ARRAY(...) or EXISTS
		// subquery doesn't start with a paren, so it's wrapped like any
		// other operand.
		if sub, ok := v.Right.(*SubqueryExpr); ok && !sub.Array && (!sub.Exists || sub.Not) {
			sw.exprTop(sub)
		} else {
			sw.str("(")
			sw.exprTop(v.Right)
			sw.str(")")
		}
	case *UnaryExpr:
		sw.unaryExpr(v)
	case *NullTest:
		// NullTest and IsExpr both model "IS [NOT] NULL" — NullTest also
		// covers DuckDB's compact ISNULL/NOTNULL/NOT-NULL spellings, which
		// aren't distinguished from each other in the AST. Always emitting
		// the keyword-with-IS form here is a normalization, not a loss: all
		// spellings are semantically identical.
		sw.exprAtLeast(v.X, precIs)
		if v.Not {
			sw.str(" IS NOT NULL")
		} else {
			sw.str(" IS NULL")
		}
	case *IsExpr:
		sw.exprAtLeast(v.X, precIs)
		sw.str(" IS ")
		if v.Not {
			sw.str("NOT ")
		}
		sw.str(v.Value)
	case *DistinctFromExpr:
		sw.exprAtLeast(v.Left, precDistinctFrom)
		sw.str(" IS ")
		if v.Not {
			sw.str("NOT ")
		}
		sw.str("DISTINCT FROM ")
		sw.exprAtLeast(v.Right, precDistinctFrom+1)
	case *BetweenExpr:
		sw.exprAtLeast(v.X, precOther)
		if v.Not {
			sw.str(" NOT BETWEEN ")
		} else {
			sw.str(" BETWEEN ")
		}
		sw.exprAtLeast(v.Low, precOther)
		sw.str(" AND ")
		sw.exprAtLeast(v.High, precOther)
	case *InExpr:
		sw.exprAtLeast(v.X, precOther)
		if v.Contains && len(v.List) == 1 {
			// No parens: `x IN (y)` would reparse as equality, not containment.
			if v.Not {
				sw.str(" NOT IN ")
			} else {
				sw.str(" IN ")
			}
			sw.exprAtLeast(v.List[0], precOther)
			return
		}
		if v.Not {
			sw.str(" NOT IN (")
		} else {
			sw.str(" IN (")
		}
		if v.Subquery != nil {
			sw.selectStatement(v.Subquery)
		} else {
			sw.exprListTop(v.List)
		}
		sw.str(")")
	case *LikeExpr:
		sw.exprAtLeast(v.X, precOther)
		sw.str(" ")
		if v.Not {
			sw.str("NOT ")
		}
		sw.str(v.Op)
		sw.str(" ")
		sw.exprAtLeast(v.Pattern, precOther)
		if v.Escape != nil {
			sw.str(" ESCAPE ")
			sw.exprAtLeast(v.Escape, precComparison)
		}
	case *CastExpr:
		if v.TryCast {
			sw.str("TRY_CAST(")
			sw.exprTop(v.X)
			sw.str(" AS ")
			sw.typeName(v.Type)
			sw.str(")")
			return
		}
		sw.exprAtLeast(v.X, precAtom)
		sw.str("::")
		sw.typeName(v.Type)
	case *CaseWhen:
		sw.str("WHEN ")
		sw.exprTop(v.Cond)
		sw.str(" THEN ")
		sw.exprTop(v.Result)
	case *CaseExpr:
		sw.caseExpr(v)
	case *StarExpr:
		sw.starExpr(v)
	case *SubqueryExpr:
		// Not is set without Exists too: SubqueryNot is its own optional
		// prefix in SubqueryExpression, reachable wherever a NOT keyword
		// can't parse as LogicalNotExpression (`x IS DISTINCT FROM NOT
		// (SELECT ...)`).
		if v.Array {
			sw.str("ARRAY")
		}
		if v.Not {
			sw.str("NOT ")
		}
		if v.Exists {
			sw.str("EXISTS ")
		}
		sw.str("(")
		sw.selectStatement(v.Select)
		sw.str(")")
	case *ListExpr:
		sw.listExpr(v)
	case *StructField:
		writeIdentPart(sw, v.Key)
		sw.str(": ")
		sw.exprTop(v.Value)
	case *StructExpr:
		sw.str("{")
		for i, f := range v.Fields {
			sw.sep(i, ", ")
			sw.exprTop(f)
		}
		sw.str("}")
	case *MapExpr:
		sw.str("MAP {")
		for i := range v.Keys {
			sw.sep(i, ", ")
			sw.exprTop(v.Keys[i])
			sw.str(": ")
			sw.exprTop(v.Values[i])
		}
		sw.str("}")
	case *IntervalExpr:
		sw.str("INTERVAL ")
		// IntervalParameter accepts only a string, an unsigned number, or a
		// ParensExpression, so anything else (a column, a sum, a negated
		// number) needs its parens back.
		if lit, ok := v.Value.(*Literal); ok && (lit.Kind == LitString || lit.Kind == LitNumber && !strings.HasPrefix(lit.Text, "-")) {
			sw.exprTop(v.Value)
		} else {
			sw.str("(")
			sw.exprTop(v.Value)
			sw.str(")")
		}
		if v.Unit != "" {
			sw.str(" ")
			sw.str(v.Unit)
		}
	case *TypeLiteral:
		sw.typeName(v.Type)
		sw.str(" '")
		sw.str(strings.ReplaceAll(v.Value, "'", "''"))
		sw.str("'")
	case *NamedArg:
		writeIdentPart(sw, v.Name)
		sw.str(" := ")
		sw.exprTop(v.Value)
	case *FunctionExpr:
		sw.functionExpr(v)
	case *WindowSpec:
		sw.windowSpec(v)
	case *DotExpr:
		sw.indirectionBase(v.X, true)
		sw.str(".")
		writeIdentPart(sw, v.Field)
	case *SliceExpr:
		sw.sliceExpr(v)
	case *LambdaExpr:
		sw.lambdaExpr(v)
	case *PositionalExpr:
		sw.str("#")
		sw.str(v.Index)
	case *DefaultExpr:
		sw.str("DEFAULT")
	case *ListComprehensionExpr:
		sw.listComprehensionExpr(v)
	case *GroupingExpr:
		sw.str("GROUPING(")
		sw.exprListTop(v.Args)
		sw.str(")")
	default:
		panic(fmt.Sprintf("duckdb/parser: Write: unhandled Expr %T", e))
	}
}

// indirectionBase prints the operand of a field access or method call
// (field) or a subscript (!field), parenthesizing the shapes that would
// otherwise absorb the indirection:
//   - A bare Ident under a field access only comes from parenthesized
//     source (`(t).x`, since an unparenthesized `t.x` is a single two-part
//     Ident), and printed flat it would merge into the dotted name: `(t).x`,
//     a struct field, would reparse as column x of table t, and `(x).f(1)`
//     as a schema-qualified function.
//   - A number would lex its trailing dot as a decimal point: `(1).x` as
//     `1. AS x`.
//   - A `::` cast's Type would take the indirection as part of the type:
//     `(a::INT)[1]` as a cast to `INT[1]`, `(a::t).k` as a cast to `t.k`.
func (sw *sqlWriter) indirectionBase(x Expr, field bool) {
	parens := false
	switch v := x.(type) {
	case *CastExpr:
		parens = !v.TryCast
	case *Ident:
		parens = field
	case *Literal:
		parens = field && v.Kind == LitNumber
	}
	if parens {
		sw.str("(")
		sw.exprTop(x)
		sw.str(")")
		return
	}
	sw.exprAtLeast(x, precAtom)
}

func (sw *sqlWriter) literal(l *Literal) {
	switch l.Kind {
	case LitString:
		sw.str("'")
		sw.str(strings.ReplaceAll(l.Text, "'", "''"))
		sw.str("'")
	case LitNumber:
		sw.str(l.Text)
	case LitNull:
		sw.str("NULL")
	case LitTrue:
		sw.str("TRUE")
	case LitFalse:
		sw.str("FALSE")
	}
}

func (sw *sqlWriter) parameter(p *Parameter) {
	switch p.Kind {
	case ParamAnonymous:
		sw.str("?")
	case ParamNumbered:
		sw.str("$")
		sw.str(p.Value)
	default: // ParamNamed
		sw.str("$")
		writeIdentPart(sw, p.Value)
	}
}

// requireOp refuses an empty operator (printing one would put its operands
// side by side, e.g. `f  (x)`, which DuckDB reparses as a function call)
// or one containing comment syntax (`--`, `/*`), which DuckDB would lex as
// a comment rather than an operator.
func requireOp(op string) {
	if op == "" {
		panic("duckdb/parser: Write: empty operator")
	}
	if strings.Contains(op, "--") || strings.Contains(op, "/*") {
		panic(fmt.Sprintf("duckdb/parser: Write: operator %q contains comment syntax", op))
	}
}

func (sw *sqlWriter) unaryExpr(u *UnaryExpr) {
	// A space between two adjacent operator tokens keeps them from lexing
	// as one: "--" starts a line comment, "~~" is LIKE, and "!!" doesn't
	// parse at all.
	requireOp(u.Op)
	inner, nested := u.X.(*UnaryExpr)
	if u.Postfix {
		sw.exprAtLeast(u.X, precAtom)
		if nested && inner.Postfix {
			sw.str(" ")
		}
		sw.str(u.Op)
		return
	}
	sw.str(u.Op)
	signedNum := false
	if lit, ok := u.X.(*Literal); ok && lit.Kind == LitNumber && (strings.HasPrefix(lit.Text, "-") || strings.HasPrefix(lit.Text, "+")) {
		signedNum = true
	}
	if startsWithLetter(u.Op) || nested && !inner.Postfix && !startsWithLetter(inner.Op) || signedNum {
		sw.str(" ")
	}
	sw.exprAtLeast(u.X, prec(u))
}

func (sw *sqlWriter) caseExpr(c *CaseExpr) {
	sw.str("CASE")
	if c.Operand != nil {
		sw.str(" ")
		sw.exprTop(c.Operand)
	}
	for _, w := range c.Whens {
		sw.str(" ")
		sw.exprTop(w)
	}
	if c.Else != nil {
		sw.str(" ELSE ")
		sw.exprTop(c.Else)
	}
	sw.str(" END")
}

func (sw *sqlWriter) starExpr(s *StarExpr) {
	if len(s.Qualifier) > 0 {
		writeDottedName(sw, s.Qualifier)
		sw.str(".")
	}
	sw.str("*")
	if len(s.Exclude) > 0 {
		// ExcludeParts, when set, must agree with Exclude: callers validate
		// Exclude, so printing names it doesn't hold would exclude columns
		// nobody checked.
		if s.ExcludeParts != nil && len(s.ExcludeParts) != len(s.Exclude) {
			panic("duckdb/parser: Write: StarExpr.ExcludeParts doesn't match Exclude")
		}
		sw.str(" EXCLUDE (")
		for i, e := range s.Exclude {
			sw.sep(i, ", ")
			if s.ExcludeParts == nil {
				writeIdentPart(sw, e)
				continue
			}
			p := s.ExcludeParts[i]
			if len(p) == 0 || p[len(p)-1] != e {
				panic("duckdb/parser: Write: StarExpr.ExcludeParts doesn't match Exclude")
			}
			writeDottedName(sw, p)
		}
		sw.str(")")
	}
	if len(s.Replace) > 0 {
		sw.str(" REPLACE (")
		for i, r := range s.Replace {
			sw.sep(i, ", ")
			sw.exprTop(r.Expr)
			sw.str(" AS ")
			writeIdentPart(sw, r.Alias)
		}
		sw.str(")")
	}
	if len(s.Rename) > 0 {
		sw.str(" RENAME (")
		for i, r := range s.Rename {
			sw.sep(i, ", ")
			writeDottedName(sw, r.From)
			sw.str(" AS ")
			writeIdentPart(sw, r.To)
		}
		sw.str(")")
	}
}

// listExpr prints both ListExpr shapes: Paren=false is a bracketed array
// literal ("[a, b]"), Paren=true is a parenthesized tuple / grouping-parens
// literal ("(a, b)" or "()" — see adaptParenthesisExpression). A one-element
// tuple keeps its trailing comma: `(a)` would reparse as grouping parens.
func (sw *sqlWriter) listExpr(l *ListExpr) {
	if l.Paren {
		sw.str("(")
		sw.exprListTop(l.Elems)
		if len(l.Elems) == 1 {
			sw.str(",")
		}
		sw.str(")")
		return
	}
	sw.str("[")
	sw.exprListTop(l.Elems)
	sw.str("]")
}

// sliceExpr prints the stop colon whenever the source had one, so an
// open-ended slice x[i:] (a list) never collapses into a bare index x[i]
// (an element). A step implies a stop colon in the grammar; checking the
// other fields too keeps a hand-built AST printing a valid slice.
func (sw *sqlWriter) sliceExpr(s *SliceExpr) {
	sw.indirectionBase(s.X, false)
	sw.str("[")
	if s.Start != nil {
		sw.exprTop(s.Start)
	}
	if s.HasStop || s.Stop != nil || s.StopMinus || s.HasStep {
		sw.str(":")
		if s.Stop != nil {
			sw.exprTop(s.Stop)
		} else if s.StopMinus {
			sw.str("-")
		}
	}
	if s.HasStep {
		sw.str(":")
		if s.Step != nil {
			sw.exprTop(s.Step)
		}
	}
	sw.str("]")
}

func (sw *sqlWriter) lambdaExpr(l *LambdaExpr) {
	if len(l.Params) == 1 {
		writeIdentPart(sw, l.Params[0])
	} else {
		sw.str("(")
		for i, p := range l.Params {
			sw.sep(i, ", ")
			writeIdentPart(sw, p)
		}
		sw.str(")")
	}
	sw.str(" -> ")
	sw.exprTop(l.Body)
}

func (sw *sqlWriter) listComprehensionExpr(l *ListComprehensionExpr) {
	sw.str("[")
	sw.exprTop(l.Expr)
	sw.str(" FOR ")
	for i, v := range l.Vars {
		sw.sep(i, ", ")
		writeIdentPart(sw, v)
	}
	sw.str(" IN ")
	sw.exprTop(l.Source)
	if l.Filter != nil {
		sw.str(" IF ")
		sw.exprTop(l.Filter)
	}
	sw.str("]")
}

func (sw *sqlWriter) functionExpr(f *FunctionExpr) {
	if f.Receiver != nil {
		sw.indirectionBase(f.Receiver, true)
		sw.str(".")
	}
	sw.functionName(f)
	sw.str("(")
	if f.Distinct {
		sw.str("DISTINCT ")
	}
	if f.All {
		sw.str("ALL ")
	}
	for i, a := range f.Args {
		sw.sep(i, ", ")
		sw.exprTop(a)
	}
	if f.OrderBy != nil {
		if len(f.Args) > 0 {
			sw.str(" ")
		}
		sw.orderByClause(f.OrderBy)
	}
	if f.IgnoreNulls {
		sw.str(" IGNORE NULLS")
	}
	if f.RespectNulls {
		sw.str(" RESPECT NULLS")
	}
	sw.str(")")
	if f.Within != nil {
		sw.str(" WITHIN GROUP (")
		sw.orderByClause(f.Within)
		sw.str(")")
	}
	if f.Filter != nil {
		sw.str(" FILTER (WHERE ")
		sw.exprTop(f.Filter)
		sw.str(")")
	}
	if f.Export {
		sw.str(" EXPORT_STATE")
	}
	if f.Over != nil {
		sw.windowSpec(f.Over)
	}
}

// syntaxFunctionNames are the words that, followed by '(', start a
// SingleExpression alternative tried before FunctionExpression (a
// SpecialFunctionExpression, CAST, GROUPING, INTERVAL, a subquery, ...).
// A function by one of these names has to be quoted or it reparses as that
// syntax instead: `"nullif"(x)` printed bare is a NULLIF missing its second
// argument, `"position"(b, a)` a POSITION missing its IN.
var syntaxFunctionNames = map[string]bool{
	"ARRAY": true, "CASE": true, "CAST": true, "COLUMNS": true, "EXISTS": true,
	"EXTRACT": true, "GROUPING": true, "GROUPING_ID": true, "INTERVAL": true,
	"LAMBDA": true, "NOT": true, "NULLIF": true, "OVERLAY": true, "POSITION": true,
	"ROW": true, "SUBSTRING": true, "TRIM": true, "TRY": true, "TRY_CAST": true,
	"UNPACK": true,
}

// functionName prints f's name so it reparses as a call to the same
// function. An unqualified name is quoted unless FunctionName accepts it
// bare (keyword-named functions like left/right are spelled bare in
// DuckDB, but `"not"(x)` printed bare is `NOT x`) and no earlier syntax
// claims it (see syntaxFunctionNames). A qualified name's first part is a
// CatalogName/SchemaName, quoted like any identifier; the rest are
// Reserved* names that take any keyword.
//
// A Syntax call (the adapter's desugared COALESCE(...)) is printed back as
// that syntax: COALESCE is parser syntax for an operator, not a catalog
// function, even though DuckDB documents it as one. A source
// `"coalesce"(x)` call isn't Syntax, so it stays a quoted call and fails
// the catalog lookup, same as in DuckDB itself.
func (sw *sqlWriter) functionName(f *FunctionExpr) {
	if f.Receiver != nil || len(f.Name) > 1 {
		for i, p := range f.Name {
			sw.sep(i, ".")
			if i == 0 && f.Receiver == nil || !isSimpleIdent(p) {
				writeIdentPart(sw, p)
			} else {
				sw.str(p)
			}
		}
		return
	}
	if len(f.Name) == 0 {
		panic("duckdb/parser: Write: FunctionExpr with no name")
	}
	p := f.Name[0]
	up := strings.ToUpper(p)
	switch {
	case f.Syntax:
		if up != "COALESCE" || !isCoalesceSyntax(f) {
			panic(fmt.Sprintf("duckdb/parser: Write: Syntax FunctionExpr %q can't be written as COALESCE(...)", p))
		}
		sw.str("COALESCE")
	case isSimpleIdent(p) && !syntaxFunctionNames[up] && isFuncNameIdent(p):
		sw.str(p)
	default:
		sw.str(`"`)
		sw.str(strings.ReplaceAll(p, `"`, `""`))
		sw.str(`"`)
	}
}

// isCoalesceSyntax reports whether f is something the COALESCE(...) syntax
// (`'COALESCE' Parens(List(Expression))`) can spell: one or more plain
// arguments and none of a call's other clauses.
func isCoalesceSyntax(f *FunctionExpr) bool {
	if len(f.Args) == 0 || f.Distinct || f.All || f.OrderBy != nil || f.IgnoreNulls || f.RespectNulls ||
		f.Within != nil || f.Filter != nil || f.Export || f.Over != nil {
		return false
	}
	for _, a := range f.Args {
		if _, ok := a.(*NamedArg); ok {
			return false
		}
	}
	return true
}

// windowSpec prints a FunctionExpr's OVER clause. A spec that's just a bare
// name (no partition/order/frame) always prints as the unparenthesized
// "OVER name" form — DuckDB accepts "OVER (name)" too, but the two aren't
// distinguished in the AST (see adaptOverClause's ParensIdentifier case).
func (sw *sqlWriter) windowSpec(w *WindowSpec) {
	sw.str(" OVER ")
	if w.Name != "" && w.PartitionBy == nil && w.OrderBy == nil && w.Frame == nil {
		writeIdentPart(sw, w.Name)
		return
	}
	sw.str("(")
	sw.windowSpecBody(w)
	sw.str(")")
}

func (sw *sqlWriter) windowSpecBody(w *WindowSpec) {
	wrote := false
	if w.Name != "" {
		writeIdentPart(sw, w.Name)
		wrote = true
	}
	if len(w.PartitionBy) > 0 {
		if wrote {
			sw.str(" ")
		}
		sw.str("PARTITION BY ")
		sw.exprListTop(w.PartitionBy)
		wrote = true
	}
	if w.OrderBy != nil {
		if wrote {
			sw.str(" ")
		}
		sw.orderByClause(w.OrderBy)
		wrote = true
	}
	if w.Frame != nil {
		if wrote {
			sw.str(" ")
		}
		sw.frameClause(w.Frame)
	}
}

func (sw *sqlWriter) frameClause(f *FrameClause) {
	sw.str(f.Unit)
	sw.str(" ")
	if f.EndBound != nil {
		sw.str("BETWEEN ")
		sw.frameBound(f.Start)
		sw.str(" AND ")
		sw.frameBound(f.EndBound)
	} else {
		sw.frameBound(f.Start)
	}
	if f.Exclude != "" {
		sw.str(" EXCLUDE ")
		sw.str(f.Exclude)
	}
}

func (sw *sqlWriter) frameBound(b *FrameBound) {
	switch b.Kind {
	case FrameUnboundedPreceding:
		sw.str("UNBOUNDED PRECEDING")
	case FrameUnboundedFollowing:
		sw.str("UNBOUNDED FOLLOWING")
	case FrameCurrentRow:
		sw.str("CURRENT ROW")
	case FramePreceding:
		sw.exprTop(b.Expr)
		sw.str(" PRECEDING")
	case FrameFollowing:
		sw.exprTop(b.Expr)
		sw.str(" FOLLOWING")
	}
}

// --- ORDER BY / GROUP BY / DISTINCT / LIMIT ---

func (sw *sqlWriter) orderByClause(o *OrderByClause) {
	sw.str("ORDER BY ")
	if o.All {
		sw.str("ALL")
		if len(o.Items) > 0 {
			sw.orderBySuffix(o.Items[0])
		}
		return
	}
	for i, it := range o.Items {
		sw.sep(i, ", ")
		sw.exprTop(it.X)
		sw.orderBySuffix(it)
	}
}

func (sw *sqlWriter) orderBySuffix(it *OrderByItem) {
	if it.Desc {
		sw.str(" DESC")
	}
	if it.HasNulls {
		if it.NullsFirst {
			sw.str(" NULLS FIRST")
		} else {
			sw.str(" NULLS LAST")
		}
	}
}

func (sw *sqlWriter) groupByClause(g *GroupByClause) {
	sw.str("GROUP BY ")
	if g.All {
		sw.str("ALL")
		return
	}
	for i, it := range g.Items {
		sw.sep(i, ", ")
		sw.groupByItem(it)
	}
}

func (sw *sqlWriter) groupByItem(g GroupByItem) {
	switch v := g.(type) {
	case *GroupByExprItem:
		sw.exprTop(v.X)
	case *GroupByEmpty:
		sw.str("()")
	case *GroupByCube:
		sw.str("CUBE (")
		sw.exprListTop(v.Items)
		sw.str(")")
	case *GroupByRollup:
		sw.str("ROLLUP (")
		sw.exprListTop(v.Items)
		sw.str(")")
	case *GroupingSets:
		sw.str("GROUPING SETS (")
		for i, s := range v.Sets {
			sw.sep(i, ", ")
			sw.groupByItem(s)
		}
		sw.str(")")
	default:
		panic(fmt.Sprintf("duckdb/parser: Write: unhandled GroupByItem %T", g))
	}
}

func (sw *sqlWriter) distinctClause(d *DistinctClause) {
	sw.str("DISTINCT")
	if len(d.On) > 0 {
		sw.str(" ON (")
		sw.exprListTop(d.On)
		sw.str(")")
	}
}

// limitClause always normalizes to LIMIT/OFFSET syntax, even when the
// source used FETCH FIRST ... ROWS ONLY / OFFSET ... ROWS (adaptLimitOffset
// folds every LimitOffset alternative into the same LimitClause shape,
// discarding which spelling was used) — semantically identical, and this
// is the simpler, more universally-recognized DuckDB form.
func (sw *sqlWriter) limitClause(l *LimitClause) {
	// A nil Limit (and not ALL) is a bare "OFFSET n": no LIMIT to print.
	if l.All || l.Limit != nil {
		sw.str("LIMIT ")
		if l.All {
			sw.str("ALL")
		} else {
			sw.exprTop(l.Limit)
		}
		if l.Percent {
			sw.str(" PERCENT")
		}
		if l.Offset != nil {
			sw.str(" ")
		}
	}
	if l.Offset != nil {
		sw.str("OFFSET ")
		sw.exprTop(l.Offset)
	}
}

// --- WITH / CTE ---

func (sw *sqlWriter) withClause(w *WithClause) {
	sw.str("WITH ")
	if w.Recursive {
		sw.str("RECURSIVE ")
	}
	for i, c := range w.CTEs {
		sw.sep(i, ", ")
		sw.cte(c)
	}
}

func (sw *sqlWriter) cte(c *CTE) {
	// RECURSIVE is unreserved, so writeIdentPart leaves it bare, but as a
	// CTE name it would read as WITH's own RECURSIVE keyword.
	if strings.EqualFold(c.Name, "recursive") {
		sw.str(`"`)
		sw.str(c.Name)
		sw.str(`"`)
	} else {
		writeIdentPart(sw, c.Name)
	}
	if len(c.ColumnNames) > 0 {
		sw.str(" (")
		for i, n := range c.ColumnNames {
			sw.sep(i, ", ")
			writeIdentPart(sw, n)
		}
		sw.str(")")
	}
	sw.str(" AS ")
	if c.Materialized != nil {
		if *c.Materialized {
			sw.str("MATERIALIZED ")
		} else {
			sw.str("NOT MATERIALIZED ")
		}
	}
	sw.str("(")
	sw.selectStatement(c.Select)
	sw.str(")")
}

func (sw *sqlWriter) windowDef(w *WindowDef) {
	writeIdentPart(sw, w.Name)
	sw.str(" AS (")
	sw.windowSpecBody(w.Spec)
	sw.str(")")
}

// --- SELECT / FROM ---

func (sw *sqlWriter) selectItem(item *SelectItem) {
	sw.exprTop(item.Expr)
	if item.Alias != "" {
		sw.str(" AS ")
		writeIdentPart(sw, item.Alias)
	}
}

func (sw *sqlWriter) fromClause(f *FromClause) {
	for i, r := range f.Refs {
		sw.sep(i, ", ")
		sw.tableRef(r)
	}
}

func (sw *sqlWriter) tableAlias(alias string) {
	if alias != "" {
		sw.str(" AS ")
		writeIdentPart(sw, alias)
	}
}

func (sw *sqlWriter) tableRef(t TableRef) {
	switch v := t.(type) {
	case *BaseTableRef:
		writeDottedName(sw, v.Name)
		sw.tableAlias(v.Alias)
		if v.At != nil {
			sw.str(" AT (")
			sw.str(v.At.Unit)
			sw.str(" => ")
			sw.exprTop(v.At.Expr)
			sw.str(")")
		}
	case *TableFunctionRef:
		if v.Lateral {
			sw.str("LATERAL ")
		}
		writeDottedName(sw, v.Name)
		sw.str("(")
		sw.exprListTop(v.Args)
		sw.str(")")
		if v.WithOrdinality {
			sw.str(" WITH ORDINALITY")
		}
		sw.tableAlias(v.Alias)
	case *TableSubqueryRef:
		if v.Lateral {
			sw.str("LATERAL ")
		}
		sw.str("(")
		sw.selectStatement(v.Select)
		sw.str(")")
		sw.tableAlias(v.Alias)
	case *ParensTableRef:
		sw.str("(")
		sw.tableRef(v.Ref)
		sw.str(")")
		sw.tableAlias(v.Alias)
	case *JoinRef:
		sw.tableRef(v.Left)
		sw.str(" ")
		sw.str(v.Type)
		sw.str(" JOIN ")
		sw.tableRef(v.Right)
		if v.On != nil {
			sw.str(" ON ")
			sw.exprTop(v.On)
		} else if len(v.Using) > 0 {
			sw.str(" USING (")
			for i, u := range v.Using {
				sw.sep(i, ", ")
				writeIdentPart(sw, u)
			}
			sw.str(")")
		}
	case *PivotRef:
		sw.pivotRef(v)
	case *UnpivotRef:
		sw.unpivotRef(v)
	default:
		panic(fmt.Sprintf("duckdb/parser: Write: unhandled TableRef %T", t))
	}
}

// pivotColumn omits "IN (...)" entirely when In is empty — the bare "ON
// col" form of the top-level PIVOT statement (PivotColumnExpression in
// adaptPivotColumnEntry) never populates In at all, asking DuckDB to
// auto-detect the pivot values; only the table-suffix form's "FOR col IN
// (...)" (PivotValueList) always has at least one entry, since its IN
// clause isn't optional in the grammar.
func (sw *sqlWriter) pivotColumn(p *PivotColumn) {
	sw.exprTop(p.Header)
	if len(p.In) == 0 {
		return
	}
	if p.Enum {
		if len(p.In) != 1 {
			panic("duckdb/parser: Write: an enum PivotColumn needs exactly one In entry")
		}
		sw.str(" IN ")
		sw.str(p.In[0]) // the source's own spelling of a single identifier
		return
	}
	sw.str(" IN (")
	for i, v := range p.In {
		sw.sep(i, ", ")
		sw.str(v) // already-formatted SQL text (or a bare name) — see adaptPivotValueList
	}
	sw.str(")")
}

// pivotRef prints the table-suffix "source PIVOT (cols FOR col1 IN (...),
// ...)" form when every For entry has an explicit IN list, since that's
// the only shape TablePivotClause's grammar accepts (its IN is mandatory,
// unlike PivotOn's — see pivotColumn's comment). When some entry has no IN
// list, it can only have come from the top-level PIVOT statement (bare
// "ON col" form), which isn't embeddable as a table suffix at all — that
// shape is handled by isPivotOrUnpivotStatement/simpleSelectCore instead,
// printing "PIVOT source ON ..." with no FROM keyword and no alias slot,
// so pivotRef itself is never called in that case.
func (sw *sqlWriter) pivotRef(v *PivotRef) {
	sw.tableRef(v.Source)
	sw.str(" PIVOT (")
	for i, c := range v.Columns {
		sw.sep(i, ", ")
		sw.selectItem(c)
	}
	sw.str(" FOR ")
	for i, p := range v.For {
		sw.sep(i, ", ")
		sw.pivotColumn(p)
	}
	if len(v.GroupBy) > 0 {
		sw.str(" GROUP BY ")
		for i, g := range v.GroupBy {
			sw.sep(i, ", ")
			writeIdentPart(sw, g)
		}
	}
	sw.str(")")
	sw.tableAlias(v.Alias)
}

// pivotStatement prints the top-level "PIVOT source ON ..." form —
// PivotKeyword comes before the source TableRef here (unlike the
// table-suffix form's "source PIVOT (...)"), and there's no alias slot
// (adaptPivotStatement never sets one).
func (sw *sqlWriter) pivotStatement(v *PivotRef) {
	sw.str("PIVOT ")
	sw.tableRef(v.Source)
	sw.str(" ON ")
	for i, p := range v.For {
		sw.sep(i, ", ")
		sw.pivotColumn(p)
	}
	if len(v.Columns) > 0 {
		sw.str(" USING ")
		for i, c := range v.Columns {
			sw.sep(i, ", ")
			sw.selectItem(c)
		}
	}
	if len(v.GroupBy) > 0 {
		sw.str(" GROUP BY ")
		for i, g := range v.GroupBy {
			sw.sep(i, ", ")
			writeIdentPart(sw, g)
		}
	}
}

// unpivotStatement prints the top-level "UNPIVOT source ON columns" form —
// UnpivotKeyword before the source TableRef, no header/name/alias (none of
// those exist in this grammar shape; adaptUnpivotStatement never sets
// them).
func (sw *sqlWriter) unpivotStatement(v *UnpivotRef) {
	sw.str("UNPIVOT ")
	sw.tableRef(v.Source)
	sw.str(" ON ")
	for i, c := range v.Columns {
		sw.sep(i, ", ")
		sw.selectItem(c)
	}
}

// isPivotOrUnpivotStatement reports whether f is really a top-level PIVOT
// or UNPIVOT statement in FromClause disguise: adaptPivotStatement and
// adaptUnpivotStatement both return a bare *SelectStatement with only From
// set (see adapter_pivot.go), the same shape a genuine bare "FROM ..."
// query produces — but PivotStatement/UnpivotStatement's grammar puts the
// keyword *before* the source TableRef with no FROM at all, so this case
// can't be printed by prefixing "FROM " onto the ref the way a real bare
// FROM can. The signal that disambiguates: PivotRef's bare "ON col" (no IN
// list) and UnpivotRef's statement form (no Header) are unreachable from
// the table-suffix grammar, which requires them (see pivotRef/pivotColumn
// and unpivotRef's comments) — so their presence here is conclusive.
func isPivotOrUnpivotStatement(f *FromClause) (Node, bool) {
	if f == nil || len(f.Refs) != 1 {
		return nil, false
	}
	switch v := f.Refs[0].(type) {
	case *PivotRef:
		for _, p := range v.For {
			if len(p.In) == 0 {
				return v, true
			}
		}
	case *UnpivotRef:
		if len(v.Header) == 0 {
			return v, true
		}
	}
	return nil, false
}

// unpivotRef prints the table-suffix "source UNPIVOT (header FOR name IN
// (columns))" form — the only shape TableUnpivotClause's grammar accepts.
// The top-level "UNPIVOT source ON columns" statement form (empty Header —
// see isPivotOrUnpivotStatement) isn't embeddable as a table suffix at
// all, so unpivotStatement handles that shape instead; unpivotRef is never
// called for it. UnpivotRef also already flattens every "FOR name IN
// (...)" group's columns together and loses which columns belong to which
// Names entry when there's more than one group (see UnpivotRef's field
// comment in ast.go) — this writer matches that same single-group
// assumption rather than trying to recover grouping the AST no longer has.
func (sw *sqlWriter) unpivotRef(v *UnpivotRef) {
	sw.tableRef(v.Source)
	sw.str(" UNPIVOT")
	if v.IncludeNulls {
		sw.str(" INCLUDE NULLS")
	}
	if v.ExcludeNulls {
		sw.str(" EXCLUDE NULLS")
	}
	sw.str(" (")
	writeNameList(sw, v.Header)
	sw.str(" FOR ")
	writeNameList(sw, v.Names)
	sw.str(" IN (")
	for i, c := range v.Columns {
		sw.sep(i, ", ")
		sw.selectItem(c)
	}
	sw.str("))")
}

// --- SelectStatement ---

func (sw *sqlWriter) selectStatement(s *SelectStatement) {
	if s.With != nil {
		sw.withClause(s.With)
		sw.str(" ")
	}

	switch {
	case s.SetOp != SetOpNone:
		sw.setOperand(s.SetLeft, s.SetOp, false)
		sw.str(" ")
		sw.str(s.SetOp.String())
		if s.SetAll {
			sw.str(" ALL")
		}
		if s.SetByName {
			sw.str(" BY NAME")
		}
		sw.str(" ")
		sw.setOperand(s.SetRight, s.SetOp, true)
	case s.Values != nil:
		sw.str("VALUES ")
		for i, row := range s.Values {
			sw.sep(i, ", ")
			sw.str("(")
			sw.exprListTop(row)
			sw.str(")")
		}
	default:
		sw.simpleSelectCore(s)
	}

	if s.Where != nil {
		sw.str(" WHERE ")
		sw.exprTop(s.Where)
	}
	if s.GroupBy != nil {
		sw.str(" ")
		sw.groupByClause(s.GroupBy)
	}
	if s.Having != nil {
		sw.str(" HAVING ")
		sw.exprTop(s.Having)
	}
	for i, wd := range s.Windows {
		if i == 0 {
			sw.str(" WINDOW ")
		} else {
			sw.str(", ")
		}
		sw.windowDef(wd)
	}
	if s.Qualify != nil {
		sw.str(" QUALIFY ")
		sw.exprTop(s.Qualify)
	}
	if s.OrderBy != nil {
		sw.str(" ")
		sw.orderByClause(s.OrderBy)
	}
	if s.Limit != nil {
		sw.str(" ")
		sw.limitClause(s.Limit)
	}
}

func (sw *sqlWriter) simpleSelectCore(s *SelectStatement) {
	if s.Columns == nil && s.Distinct == nil {
		if ref, ok := isPivotOrUnpivotStatement(s.From); ok {
			switch v := ref.(type) {
			case *PivotRef:
				sw.pivotStatement(v)
			case *UnpivotRef:
				sw.unpivotStatement(v)
			}
			return
		}
		// Bare "FROM ..." — also what a PIVOT/UNPIVOT-as-statement with an
		// explicit IN list adapts to (adaptPivotStatement/
		// adaptUnpivotStatement only ever set From), which DuckDB's
		// "FROM-first" syntax expresses identically to "SELECT * FROM ...".
		if s.From != nil {
			sw.str("FROM ")
			sw.fromClause(s.From)
		}
		return
	}
	sw.str("SELECT")
	if s.Distinct != nil {
		sw.str(" ")
		sw.distinctClause(s.Distinct)
	}
	if len(s.Columns) > 0 {
		sw.str(" ")
		for i, c := range s.Columns {
			sw.sep(i, ", ")
			sw.selectItem(c)
		}
	}
	if s.From != nil {
		sw.str(" FROM ")
		sw.fromClause(s.From)
	}
}

// setOperand prints one side of a UNION/INTERSECT/EXCEPT combination,
// adding parens when needed to reproduce the original grouping: when child
// carries its own WITH/ORDER BY/LIMIT (those only apply to a single
// operand in the source if it was itself parenthesized — see
// adaptSelectAtom's SelectParens case), or when parentOp is the
// tighter-binding INTERSECT and child is the looser UNION/EXCEPT (see
// adaptSelectSetOpChain / adaptIntersectChain's two-tier precedence), or
// when child is a right operand set operation that doesn't bind tighter
// than parentOp — both tiers are left-associative, so a flat
// `a EXCEPT b EXCEPT c` means `(a EXCEPT b) EXCEPT c`.
func (sw *sqlWriter) setOperand(child *SelectStatement, parentOp SetOp, right bool) {
	looser := child.SetOp == SetOpUnion || child.SetOp == SetOpExcept
	needsParens := child.With != nil || child.OrderBy != nil || child.Limit != nil ||
		(parentOp == SetOpIntersect && looser) ||
		(right && child.SetOp != SetOpNone && (parentOp == SetOpIntersect || looser))
	if needsParens {
		sw.str("(")
		sw.selectStatement(child)
		sw.str(")")
		return
	}
	sw.selectStatement(child)
}
