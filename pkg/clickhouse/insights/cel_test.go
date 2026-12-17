package insights

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCELEventTableFilters(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name     string
		exprs    []string
		wantSQL  string
		wantArgs []any
	}{
		{
			name:     "event.name equality",
			exprs:    []string{`event.name == "app/order.created"`},
			wantSQL:  "event_name = ?",
			wantArgs: []any{"app/order.created"},
		},
		{
			name:     "event.id inequality",
			exprs:    []string{`event.id != "01ABC"`},
			wantSQL:  "event_id != ?",
			wantArgs: []any{"01ABC"},
		},
		{
			name:     "event.v equals null",
			exprs:    []string{`event.v == null`},
			wantSQL:  "event_v = ''",
			wantArgs: nil,
		},
		{
			name:     "event.v not equals string keeps unversioned superset",
			exprs:    []string{`event.v != "2025-01-01"`},
			wantSQL:  "(event_v = '' OR event_v != ?)",
			wantArgs: []any{"2025-01-01"},
		},
		{
			name:     "event.ts numeric range",
			exprs:    []string{`event.ts >= 1700000000000`},
			wantSQL:  "event_ts >= ?",
			wantArgs: []any{int64(1700000000000)},
		},
		{
			name:     "nested JSON string equality",
			exprs:    []string{`event.data.user.role == "admin"`},
			wantSQL:  "JSONExtractString(event_data, ?, ?) = ?",
			wantArgs: []any{"user", "role", "admin"},
		},
		{
			name:     "JSON array index converts 0-based CEL to 1-based ClickHouse",
			exprs:    []string{`event.data.items[0].sku == "SKU-1"`},
			wantSQL:  "JSONExtractString(event_data, ?, ?, ?) = ?",
			wantArgs: []any{"items", 1, "sku", "SKU-1"},
		},
		{
			name:     "JSON numeric less-than includes NOT JSONHas for superset",
			exprs:    []string{`event.data.amount < 5`},
			wantSQL:  "(JSONExtractFloat(event_data, ?) < ? OR NOT JSONHas(event_data, ?))",
			wantArgs: []any{"amount", float64(5), "amount"},
		},
		{
			name:     "JSON negative numeric literal is unconstrained superset",
			exprs:    []string{`event.data.amount < -5`},
			wantSQL:  "",
			wantArgs: nil,
		},
		{
			name:     "JSON numeric greater-than",
			exprs:    []string{`event.data.amount > 10.5`},
			wantSQL:  "JSONExtractFloat(event_data, ?) > ?",
			wantArgs: []any{"amount", float64(10.5)},
		},
		{
			name:     "JSON boolean equality",
			exprs:    []string{`event.data.active == true`},
			wantSQL:  "JSONExtractBool(event_data, ?) = ?",
			wantArgs: []any{"active", true},
		},
		{
			name:     "JSON null check uses JSONType",
			exprs:    []string{`event.data.deleted_at == null`},
			wantSQL:  "JSONType(event_data, ?) = 'Null'",
			wantArgs: []any{"deleted_at"},
		},
		{
			name:     "JSON not-null check is unconstrained to avoid false negatives on empty objects",
			exprs:    []string{`event.data.deleted_at != null`},
			wantSQL:  "",
			wantArgs: nil,
		},
		{
			name:     "JSON non-null inequality left unconstrained for superset",
			exprs:    []string{`event.data.status != "ok"`},
			wantSQL:  "",
			wantArgs: nil,
		},
		{
			name:     "OR with one unconstrained branch becomes unconstrained",
			exprs:    []string{`event.name == "a" || event.data.x != "b"`},
			wantSQL:  "",
			wantArgs: nil,
		},
		{
			name:     "negated boolean logic left unconstrained",
			exprs:    []string{`!(event.name == "a" && event.data.x == 1)`},
			wantSQL:  "",
			wantArgs: nil,
		},
		{
			name:     "composite list literal left unconstrained",
			exprs:    []string{`event.data.tags == ["a", "b"]`},
			wantSQL:  "",
			wantArgs: nil,
		},
		{
			name:     "bracket key with quote is bound safely as parameter",
			exprs:    []string{`event.data.foo["x') OR 1=1 OR ('"] == "y" && event.data.vars.q == "z"`},
			wantSQL:  "((JSONExtractString(event_data, ?, ?) = ?) AND (JSONExtractString(event_data, ?, ?) = ?))",
			wantArgs: []any{"foo", "x') OR 1=1 OR ('", "y", "vars", "q", "z"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			filters, err := CELEventTableFilters(ctx, tc.exprs)
			require.NoError(t, err)
			sqlText, args, err := RenderWhereSQL(filters)
			require.NoError(t, err)
			require.Equal(t, tc.wantSQL, sqlText)
			require.Equal(t, tc.wantArgs, args)
		})
	}
}

func TestCELEventAndOutputFiltersForRuns(t *testing.T) {
	ctx := context.Background()

	t.Run("event-only expression goes to CELEventFilters wrapped in arrayExists", func(t *testing.T) {
		evFilters, err := CELEventFilters(ctx, []string{`event.name == "order/paid" && event.data.total > 100`})
		require.NoError(t, err)
		sqlText, args, err := RenderWhereSQL(evFilters)
		require.NoError(t, err)
		require.Equal(t,
			"arrayExists(x -> (((JSONExtractString(x, ?) = ?) AND (JSONExtractFloat(x, ?, ?) > ?))), inputs)",
			sqlText,
		)
		require.Equal(t, []any{"name", "order/paid", "data", "total", float64(100)}, args)

		outFilters, err := CELOutputFilters(ctx, []string{`event.name == "order/paid" && event.data.total > 100`})
		require.NoError(t, err)
		require.Empty(t, outFilters)
	})

	t.Run("mixed AND splits cleanly between event and output filters", func(t *testing.T) {
		exprs := []string{`event.name == "order/paid" && output.ok == true`}

		evFilters, err := CELEventFilters(ctx, exprs)
		require.NoError(t, err)
		evSQL, evArgs, err := RenderWhereSQL(evFilters)
		require.NoError(t, err)
		require.Equal(t, "arrayExists(x -> (JSONExtractString(x, ?) = ?), inputs)", evSQL)
		require.Equal(t, []any{"name", "order/paid"}, evArgs)

		outFilters, err := CELOutputFilters(ctx, exprs)
		require.NoError(t, err)
		outSQL, outArgs, err := RenderWhereSQL(outFilters)
		require.NoError(t, err)
		require.Equal(t, "JSONExtractBool(coalesce(output, ''), ?) = ?", outSQL)
		require.Equal(t, []any{"ok", true}, outArgs)
	})

	t.Run("mixed OR stays whole in CELOutputFilters", func(t *testing.T) {
		exprs := []string{`event.name == "order/paid" || output.ok == true`}

		evFilters, err := CELEventFilters(ctx, exprs)
		require.NoError(t, err)
		require.Empty(t, evFilters)

		outFilters, err := CELOutputFilters(ctx, exprs)
		require.NoError(t, err)
		outSQL, outArgs, err := RenderWhereSQL(outFilters)
		require.NoError(t, err)
		require.Contains(t, outSQL, "arrayExists(x -> (JSONExtractString(x, ?) = ?), inputs)")
		require.Contains(t, outSQL, "OR")
		require.Contains(t, outSQL, "JSONExtractBool(coalesce(output, ''), ?) = ?")
		require.Equal(t, []any{"name", "order/paid", "ok", true}, outArgs)
	})

	t.Run("bare output and error predicates", func(t *testing.T) {
		outFilters, err := CELOutputFilters(ctx, []string{`output == "done" && error == null`})
		require.NoError(t, err)
		sqlText, args, err := RenderWhereSQL(outFilters)
		require.NoError(t, err)
		require.Equal(t,
			"((JSONExtractString(coalesce(output, '')) = ?) AND (JSONType(coalesce(error, '')) = 'Null'))",
			sqlText,
		)
		require.Equal(t, []any{"done"}, args)
	})

	t.Run("dotted keys on runs.inputs query raw JSON strings directly", func(t *testing.T) {
		// Including `vars` bypasses pkg/expr's string-literal lifting so the
		// bracket key reaches parseCELFieldPath directly.
		evFilters, err := CELEventFilters(ctx, []string{`event.data["a.b"] == "val" && event.data.vars.q == "1"`})
		require.NoError(t, err)
		sqlText, args, err := RenderWhereSQL(evFilters)
		require.NoError(t, err)
		require.Equal(t,
			"arrayExists(x -> (((JSONExtractString(x, ?, ?) = ?) AND (JSONExtractString(x, ?, ?, ?) = ?))), inputs)",
			sqlText,
		)
		require.Equal(t, []any{"data", "a.b", "val", "data", "vars", "q", "1"}, args)

		// Without `vars`, pkg/expr lifts the bracket string literal and leaves
		// the prefilter unconstrained (strict superset, zero false negatives).
		liftedFilters, err := CELEventFilters(ctx, []string{`event.data["a.b"] == "val"`})
		require.NoError(t, err)
		liftedSQL, liftedArgs, err := RenderWhereSQL(liftedFilters)
		require.NoError(t, err)
		require.Empty(t, liftedSQL)
		require.Nil(t, liftedArgs)
	})

	t.Run("dotted keys on runs.output query raw JSON strings directly", func(t *testing.T) {
		outFilters, err := CELOutputFilters(ctx, []string{`output["user.role"] == "admin" && output.vars.q == "1"`})
		require.NoError(t, err)
		sqlText, args, err := RenderWhereSQL(outFilters)
		require.NoError(t, err)
		require.Equal(t,
			"((JSONExtractString(coalesce(output, ''), ?) = ?) AND (JSONExtractString(coalesce(output, ''), ?, ?) = ?))",
			sqlText,
		)
		require.Equal(t, []any{"user.role", "admin", "vars", "q", "1"}, args)
	})

	t.Run("not-null on runs.inputs and runs.output is unconstrained for empty objects", func(t *testing.T) {
		evFilters, err := CELEventFilters(ctx, []string{`event.data.meta != null`})
		require.NoError(t, err)
		evSQL, evArgs, err := RenderWhereSQL(evFilters)
		require.NoError(t, err)
		require.Empty(t, evSQL)
		require.Nil(t, evArgs)

		outFilters, err := CELOutputFilters(ctx, []string{`output.meta != null`})
		require.NoError(t, err)
		outSQL, outArgs, err := RenderWhereSQL(outFilters)
		require.NoError(t, err)
		require.Empty(t, outSQL)
		require.Nil(t, outArgs)
	})

	t.Run("macros are rejected", func(t *testing.T) {
		_, err := CELEventTableFilters(ctx, []string{`event.data.items.exists(i, i == 1)`})
		require.Error(t, err)
		require.Contains(t, err.Error(), "macros")
	})

	t.Run("invalid CEL returns parse error", func(t *testing.T) {
		_, err := CELEventFilters(ctx, []string{`event.name ==`})
		require.Error(t, err)
	})

	t.Run("JSON numeric pushdown binds float64 for integers above 2^53", func(t *testing.T) {
		filters, err := CELEventTableFilters(ctx, []string{`event.data.user_id == 1234567890123456789`})
		require.NoError(t, err)
		sqlText, args, err := RenderWhereSQL(filters)
		require.NoError(t, err)
		require.Equal(t, "JSONExtractFloat(event_data, ?) = ?", sqlText)
		require.Equal(t, []any{"user_id", float64(1234567890123456789)}, args)

		runFilters, err := CELEventFilters(ctx, []string{`event.ts == 1234567890123456789`})
		require.NoError(t, err)
		runSQL, runArgs, err := RenderWhereSQL(runFilters)
		require.NoError(t, err)
		require.Equal(t, "arrayExists(x -> (JSONExtractFloat(x, ?) = ?), inputs)", runSQL)
		require.Equal(t, []any{"ts", float64(1234567890123456789)}, runArgs)
	})

	t.Run("bracket keys unescape escaped quotes and skip unknown escapes", func(t *testing.T) {
		pathArgs, ok := parseCELFieldPath(`data["a\"b"]["c\\d"]`)
		require.True(t, ok)
		require.Equal(t, []any{"data", `a"b`, `c\d`}, pathArgs)

		_, ok = parseCELFieldPath(`data["\u0041"]`)
		require.False(t, ok)
	})
}
