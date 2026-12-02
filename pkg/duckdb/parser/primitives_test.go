package parser

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/duckdb/parser/grammar"
	"github.com/inngest/inngest/pkg/duckdb/parser/peg"
)

// testAlloc stands in for the evaluator's arena allocator in tests that
// call a peg.Primitive directly rather than through a full Parse.
func testAlloc(n peg.Node) *peg.Node { return new(n) }

func testKeywordSets() *KeywordSets {
	return NewKeywordSets(
		[]string{"ALL", "SELECT", "AND"}, // reserved
		[]string{"ABORT"},                // unreserved
		[]string{"BETWEEN"},              // column_name
		[]string{"ASOF"},                 // func_name
		[]string{"INT"},                  // type_name
	)
}

func TestStrictIdentifierPrimitive(t *testing.T) {
	prims := Primitives(testKeywordSets())
	ident := prims["TableName"]

	n, next, ok := ident(testAlloc, "orders", 0)
	require.True(t, ok)
	require.Equal(t, "orders", n.Value)
	require.Equal(t, 6, next)

	// unreserved keyword is fine as an identifier
	n, _, ok = ident(testAlloc, "abort", 0)
	require.True(t, ok)
	require.Equal(t, "abort", n.Value)

	// a reserved keyword is NOT fine, unquoted
	_, _, ok = ident(testAlloc, "select", 0)
	require.False(t, ok)

	// quoted identifiers are always fine, even reserved words, with "" unescaping
	n, next, ok = ident(testAlloc, `"say ""hi"""`, 0)
	require.True(t, ok)
	require.Equal(t, `say "hi"`, n.Value)
	require.Equal(t, len(`"say ""hi"""`), next)
}

func TestPermissiveIdentifierPrimitive(t *testing.T) {
	prims := Primitives(testKeywordSets())
	reserved := prims["ReservedTableName"]

	n, _, ok := reserved(testAlloc, "select", 0)
	require.True(t, ok)
	require.Equal(t, "select", n.Value)
}

func TestKeywordCategoryPrimitive(t *testing.T) {
	prims := Primitives(testKeywordSets())
	unreserved := prims["UnreservedKeyword"]

	n, _, ok := unreserved(testAlloc, "ABORT", 0)
	require.True(t, ok)
	require.Equal(t, "ABORT", n.Value)

	_, _, ok = unreserved(testAlloc, "orders", 0)
	require.False(t, ok)
}

func TestNumberLiteralPrimitive(t *testing.T) {
	prims := Primitives(testKeywordSets())
	num := prims["NumberLiteral"]

	for _, tc := range []string{"42", "-3.14", "+7", "1.5e10", "1E-3"} {
		n, next, ok := num(testAlloc, tc, 0)
		require.Truef(t, ok, "expected %q to match", tc)
		require.Equal(t, tc, n.Text)
		require.Equal(t, len(tc), next)
	}
	_, _, ok := num(testAlloc, "abc", 0)
	require.False(t, ok)
}

func TestStringLiteralPrimitive(t *testing.T) {
	prims := Primitives(testKeywordSets())
	str := prims["StringLiteral"]

	n, next, ok := str(testAlloc, `'it''s here'`, 0)
	require.True(t, ok)
	require.Equal(t, "it's here", n.Value)
	require.Equal(t, len(`'it''s here'`), next)
}

func TestOperatorLiteralPrimitive(t *testing.T) {
	prims := Primitives(testKeywordSets())
	op := prims["OperatorLiteral"]

	n, next, ok := op(testAlloc, "<=> rest", 0)
	require.True(t, ok)
	require.Equal(t, "<=>", n.Text)
	require.Equal(t, 3, next)

	// Comparison spellings belong to ComparisonExpressionTail, including
	// once a trailing sign is split off (`a=-1` is `a = -1`).
	for _, in := range []string{"= b", "== b", "!= b", "<> b", "< b", "> b", "<= b", ">= b", "-> b", "=-1", "<-1", ">=+1"} {
		_, _, ok := op(testAlloc, in, 0)
		require.Falsef(t, ok, "OperatorLiteral must not claim %q", in)
	}

	// Trailing '+'/'-' stays part of the operator only when it contains
	// one of ~!@#%^&|`? (the Postgres lexer rule).
	for _, tc := range []struct{ in, want string }{
		{"<=>-1", "<=>"},
		{"@-1", "@-"},
		{"=~-1", "=~-"},
		{"<->b", "<->"},
		// Comment openers (`--`, `/*`) end an operator token instead of
		// being consumed into it.
		{"!-- comment", "!"},
		{"!/* comment */", "!"},
		{"+/* comment */", "+"},
	} {
		n, _, ok := op(testAlloc, tc.in, 0)
		require.Truef(t, ok, "expected %q to match", tc.in)
		require.Equal(t, tc.want, n.Text)
	}
	for _, in := range []string{"-- comment", "/* comment */"} {
		_, _, ok := op(testAlloc, in, 0)
		require.Falsef(t, ok, "OperatorLiteral must not claim %q", in)
	}
}

// TestOperatorLiteralReservesLowerPrecedenceSymbols guards re-vendors: every
// symbol spelling of ComparisonOperator and LikeVariations must stay out of
// OperatorLiteral's reach, or it silently binds at OtherOperator level.
func TestOperatorLiteralReservesLowerPrecedenceSymbols(t *testing.T) {
	g, _, err := grammar.Load()
	require.NoError(t, err)

	var symbols []string
	seen := map[string]bool{}
	var collect func(e peg.Expr)
	collect = func(e peg.Expr) {
		switch e.Kind {
		case peg.ExprLiteral:
			if !isWordLiteral(e.Literal) {
				symbols = append(symbols, e.Literal)
			}
		case peg.ExprRef:
			if rule, ok := g.Rules[e.Ref]; ok && !seen[e.Ref] {
				seen[e.Ref] = true
				collect(rule.Expr)
			}
		}
		for _, c := range e.Children {
			collect(c)
		}
	}
	collect(g.Rules["ComparisonOperator"].Expr)
	collect(g.Rules["LikeVariations"].Expr)
	require.Contains(t, symbols, "~~~")
	require.Contains(t, symbols, "<>")

	op := Primitives(testKeywordSets())["OperatorLiteral"]
	for _, sym := range symbols {
		require.Contains(t, operatorLiteralReserved, sym)
		_, _, ok := op(testAlloc, sym+" b", 0)
		require.Falsef(t, ok, "OperatorLiteral must not claim %q", sym)
	}
}

func TestSymbolTokensFromAnyOp(t *testing.T) {
	g, _, err := grammar.Load()
	require.NoError(t, err)
	tokens, err := symbolTokens(g)
	require.NoError(t, err)
	for _, want := range []string{"<=", ">=", "<>", "!=", "==", "->>", "<@", "<<", "->"} {
		require.Contains(t, tokens, want)
	}
	for _, tok := range tokens {
		require.Greater(t, len(tok), 1, "single-char operators can't be split")
	}
}

func TestEndOfInputPrimitive(t *testing.T) {
	prims := Primitives(testKeywordSets())
	eof := prims["EndOfInput"]

	_, _, ok := eof(testAlloc, "", 0)
	require.True(t, ok)
	_, _, ok = eof(testAlloc, "x", 0)
	require.False(t, ok)
}

func TestSkipSQLTrivia(t *testing.T) {
	input := "  -- a comment\n/* block\n comment */  select"
	pos := SkipSQLTrivia(input, 0)
	require.Equal(t, "select", input[pos:])
}

func TestNumberLiteralUnderscoreSeparators(t *testing.T) {
	cases := []struct{ sql, want string }{
		{"SELECT 1_000", "SELECT 1_000"},
		{"SELECT 1_000.000_1", "SELECT 1_000.000_1"},
		{"SELECT 1e1_0", "SELECT 1e1_0"},
		{"SELECT .5_5", "SELECT .5_5"},
		// Like DuckDB, a '_' not between two digits ends the number.
		{"SELECT 1__0", "SELECT 1 AS __0"},
		{"SELECT 1_", "SELECT 1 AS _"},
		{"SELECT 1_e1", "SELECT 1 AS _e1"},
	}
	for _, c := range cases {
		stmt, err := ParseString(c.sql)
		require.NoError(t, err, c.sql)
		require.Equal(t, c.want, String(stmt), c.sql)
	}
}
