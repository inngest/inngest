package insights

import (
	"strings"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/stretchr/testify/require"
)

func TestSecurityTenantIsolation(t *testing.T) {
	runsView := viewCallSQL(logicalTables[TableRuns]) + " AS runs"
	eventsView := viewCallSQL(logicalTables[TableEvents]) + " AS events"

	tests := []struct {
		name           string
		query          string
		wantSQL        string
		wantContains   []string
		wantNotContain []string
		wantErr        string
	}{
		// Expression CTE & alias isolation
		{
			name:    "expression CTE shadowing logical table still remaps FROM table",
			query:   "WITH 1 AS runs, runs AS x SELECT * FROM runs",
			wantSQL: "WITH 1 AS runs, runs AS x SELECT * FROM " + runsView + " LIMIT 1000",
		},
		{
			name:    "expression CTE + derived table alias cannot validate separate table",
			query:   "WITH 1 AS run_trace_spans_flat, run_trace_spans_flat AS x SELECT * FROM (SELECT 1 FROM events LIMIT 1) AS run_trace_spans_flat CROSS JOIN run_trace_spans_flat AS t2",
			wantErr: "unknown table",
		},
		{
			name:    "derived table alias cannot validate separate table",
			query:   "SELECT * FROM (SELECT 1 FROM events LIMIT 1) AS secret_tbl CROSS JOIN secret_tbl AS t2",
			wantErr: "unknown table",
		},
		{
			name:    "FROM table alias cannot validate separate table",
			query:   "SELECT * FROM runs AS secret_tbl CROSS JOIN secret_tbl AS t2",
			wantErr: "unknown table",
		},

		// CTE scope isolation across set operations
		{
			name:    "UNION ALL arm 2 cannot inherit arm 1 CTE",
			query:   "WITH x AS (SELECT id FROM runs) SELECT id FROM x UNION ALL SELECT id FROM x",
			wantErr: "unknown table",
		},
		{
			name:    "UNION DISTINCT arm 2 cannot inherit arm 1 CTE",
			query:   "WITH x AS (SELECT id FROM runs) SELECT id FROM x UNION DISTINCT SELECT id FROM x",
			wantErr: "unknown table",
		},
		{
			name:    "EXCEPT arm 2 cannot inherit arm 1 CTE",
			query:   "WITH x AS (SELECT id FROM runs) SELECT id FROM x EXCEPT SELECT id FROM x",
			wantErr: "unknown table",
		},
		{
			name:    "INTERSECT arm 2 cannot inherit arm 1 CTE",
			query:   "WITH x AS (SELECT id FROM runs) SELECT id FROM x INTERSECT SELECT id FROM x",
			wantErr: "unknown table",
		},
		{
			name:    "UNION ALL arm 2 with logical table name remaps table instead of reusing arm 1 CTE",
			query:   "WITH events AS (SELECT '' AS id FROM events LIMIT 0) SELECT id FROM events UNION ALL SELECT id FROM events",
			wantSQL: "SELECT * FROM (WITH __inngest_cte_0 AS (SELECT '' AS id FROM " + eventsView + " LIMIT 0) SELECT id FROM __inngest_cte_0 AS events UNION ALL SELECT id FROM " + eventsView + ") LIMIT 1000",
		},
		{
			name:    "UNION ALL 3rd arm cannot inherit arm 1 CTE",
			query:   "WITH x AS (SELECT id FROM runs) SELECT id FROM x UNION ALL SELECT id FROM runs UNION ALL SELECT id FROM x",
			wantErr: "unknown table",
		},

		// Branch-local WITH in later set-operation arms
		{
			name:    "UNION ALL arm 2 with local WITH rejected",
			query:   "SELECT id FROM runs UNION ALL WITH x AS (SELECT id FROM runs) SELECT id FROM x",
			wantErr: "WITH in a later set-operation arm is not supported",
		},
		{
			name:    "UNION DISTINCT arm 2 with local WITH rejected",
			query:   "SELECT id FROM runs UNION DISTINCT WITH x AS (SELECT id FROM runs) SELECT id FROM x",
			wantErr: "WITH in a later set-operation arm is not supported",
		},
		{
			name:    "EXCEPT arm 2 with local WITH rejected",
			query:   "SELECT id FROM runs EXCEPT WITH x AS (SELECT id FROM runs) SELECT id FROM x",
			wantErr: "WITH in a later set-operation arm is not supported",
		},
		{
			name:    "INTERSECT arm 2 with local WITH rejected",
			query:   "SELECT id FROM runs INTERSECT WITH x AS (SELECT id FROM runs) SELECT id FROM x",
			wantErr: "WITH in a later set-operation arm is not supported",
		},
		{
			name:    "branch-local WITH guard also rejects non-Insights table names",
			query:   "SELECT count() FROM runs UNION ALL WITH x AS (SELECT id FROM runs) SELECT count() FROM example_operational_records",
			wantErr: "WITH in a later set-operation arm is not supported",
		},

		// CTE shadowing logical table names & mangling
		{
			name:    "CTE shadowing logical table remaps inner table and mangles CTE",
			query:   "WITH runs AS (SELECT * FROM runs) SELECT id FROM runs",
			wantSQL: "WITH __inngest_cte_0 AS (SELECT * FROM " + runsView + ") SELECT id FROM __inngest_cte_0 AS runs LIMIT 1000",
		},
		{
			name:    "CTE with uppercase logical table name does not shadow lowercase table",
			query:   "WITH RUNS AS (SELECT id FROM events) SELECT id FROM runs",
			wantSQL: "WITH __inngest_cte_0 AS (SELECT id FROM " + eventsView + ") SELECT id FROM " + runsView + " LIMIT 1000",
		},
		{
			name:    "referenced CTE in FROM is mangled",
			query:   "WITH recent AS (SELECT id, status FROM runs) SELECT recent.id, status FROM recent",
			wantSQL: "WITH __inngest_cte_0 AS (SELECT id, status FROM " + runsView + ") SELECT recent.id, status FROM __inngest_cte_0 AS recent LIMIT 1000",
		},
		{
			name:    "referenced CTE in JOIN is mangled",
			query:   "WITH recent AS (SELECT id FROM runs) SELECT e.id, recent.id FROM events AS e JOIN recent ON e.id = recent.id",
			wantSQL: "WITH __inngest_cte_0 AS (SELECT id FROM " + runsView + ") SELECT e.id, recent.id FROM " + viewCallSQL(logicalTables[TableEvents]) + " AS e JOIN __inngest_cte_0 AS recent ON e.id = recent.id LIMIT 1000",
		},
		{
			name:    "aliased CTE mangles definition and reference without duplicate AS",
			query:   "WITH recent AS (SELECT id FROM runs) SELECT c.id FROM recent AS c",
			wantSQL: "WITH __inngest_cte_0 AS (SELECT id FROM " + runsView + ") SELECT c.id FROM __inngest_cte_0 AS c LIMIT 1000",
		},
		{
			name:    "self-aliased CTE preserves alias qualifier",
			query:   "WITH a AS (SELECT id FROM runs) SELECT a.id FROM a AS a",
			wantSQL: "WITH __inngest_cte_0 AS (SELECT id FROM " + runsView + ") SELECT a.id FROM __inngest_cte_0 AS a LIMIT 1000",
		},
		{
			name:    "chained CTEs resolve and mangle independently",
			query:   "WITH a AS (SELECT id FROM runs), b AS (SELECT a.id FROM a) SELECT b.id FROM b",
			wantSQL: "WITH __inngest_cte_0 AS (SELECT id FROM " + runsView + "), __inngest_cte_1 AS (SELECT a.id FROM __inngest_cte_0 AS a) SELECT b.id FROM __inngest_cte_1 AS b LIMIT 1000",
		},
		{
			name:    "CTE referenced inside FROM subquery resolves and mangles",
			query:   "WITH a AS (SELECT id FROM runs) SELECT sub.id FROM (SELECT a.id FROM a) AS sub",
			wantSQL: "WITH __inngest_cte_0 AS (SELECT id FROM " + runsView + ") SELECT sub.id FROM (SELECT a.id FROM __inngest_cte_0 AS a) AS sub LIMIT 1000",
		},
		{
			name:    "CTE referenced inside WHERE IN subquery resolves and mangles",
			query:   "WITH a AS (SELECT id FROM runs) SELECT id FROM events WHERE id IN (SELECT id FROM a)",
			wantSQL: "WITH __inngest_cte_0 AS (SELECT id FROM " + runsView + ") SELECT id FROM " + eventsView + " WHERE id IN (SELECT id FROM __inngest_cte_0 AS a) LIMIT 1000",
		},
		{
			name:    "nested WITH shadowing outer CTE name mangles to distinct names",
			query:   "WITH x AS (SELECT id FROM runs), y AS (WITH x AS (SELECT id FROM events) SELECT x.id FROM x) SELECT x.id, y.id FROM x JOIN y ON x.id = y.id",
			wantSQL: "WITH __inngest_cte_0 AS (SELECT id FROM " + runsView + "), __inngest_cte_1 AS (WITH __inngest_cte_2 AS (SELECT id FROM " + eventsView + ") SELECT x.id FROM __inngest_cte_2 AS x) SELECT x.id, y.id FROM __inngest_cte_0 AS x JOIN __inngest_cte_1 AS y ON x.id = y.id LIMIT 1000",
		},
		{
			name:    "user CTE named __inngest_cte_0 cannot collide with mangled sibling CTE",
			query:   "WITH a AS (SELECT id FROM runs), __inngest_cte_0 AS (SELECT id FROM events) SELECT a.id, __inngest_cte_0.id FROM a JOIN __inngest_cte_0 ON a.id = __inngest_cte_0.id",
			wantSQL: "WITH __inngest_cte_1 AS (SELECT id FROM " + runsView + "), __inngest_cte_2 AS (SELECT id FROM " + eventsView + ") SELECT a.id, __inngest_cte_0.id FROM __inngest_cte_1 AS a JOIN __inngest_cte_2 AS __inngest_cte_0 ON a.id = __inngest_cte_0.id LIMIT 1000",
		},
		{
			name:    "expression CTE stays untouched",
			query:   "WITH 1 AS x SELECT x FROM events",
			wantSQL: "WITH 1 AS x SELECT x FROM " + eventsView + " LIMIT 1000",
		},
		{
			name:    "CTE with UNION ALL body works and mangles",
			query:   "WITH u AS (SELECT id FROM runs UNION ALL SELECT id FROM events) SELECT u.id FROM u",
			wantSQL: "WITH __inngest_cte_0 AS (SELECT id FROM " + runsView + " UNION ALL SELECT id FROM " + eventsView + ") SELECT u.id FROM __inngest_cte_0 AS u LIMIT 1000",
		},
		{
			name:    "qualified wildcard on CTE works with mangled CTE",
			query:   "WITH recent AS (SELECT id FROM runs) SELECT recent.* FROM recent",
			wantSQL: "WITH __inngest_cte_0 AS (SELECT id FROM " + runsView + ") SELECT recent.* FROM __inngest_cte_0 AS recent LIMIT 1000",
		},

		// Unscoped IN / GLOBAL IN / NOT IN / functional in* / nested paren / lambda shadowing
		{
			name:    "bare table on RHS of IN rejected",
			query:   "SELECT id FROM events WHERE (id) IN events",
			wantErr: "IN operand",
		},
		{
			name:    "scalar subquery alias cannot leak to validate outer IN events",
			query:   "SELECT (SELECT 1 AS events FROM events LIMIT 1), id FROM events WHERE (id) IN events",
			wantErr: "IN operand",
		},
		{
			name:    "later scalar subquery alias cannot clear outer IN events",
			query:   "SELECT id FROM events WHERE (id) IN events AND 1 = (SELECT 1 AS events FROM events LIMIT 1)",
			wantErr: "IN operand",
		},
		{
			name:    "same-query SELECT alias cannot validate IN bare table identifier",
			query:   "SELECT 1 AS events, id FROM events WHERE (id) IN events",
			wantErr: "IN operand",
		},
		{
			name:    "FROM table alias cannot validate IN bare table identifier",
			query:   "SELECT id FROM events AS run_trace_spans_flat WHERE (id) IN run_trace_spans_flat",
			wantErr: "IN operand",
		},
		{
			name:    "db.table path on RHS of IN rejected",
			query:   "SELECT id FROM events WHERE (id) IN system.tables",
			wantErr: "IN operand",
		},
		{
			name:    "GLOBAL IN bare table rejected",
			query:   "SELECT id FROM events WHERE (id) GLOBAL IN events",
			wantErr: "IN operand",
		},
		{
			name:    "GLOBAL IN db.table rejected",
			query:   "SELECT id FROM events WHERE (id) GLOBAL IN system.tables",
			wantErr: "IN operand",
		},
		{
			name:    "NOT IN bare table rejected",
			query:   "SELECT id FROM events WHERE (id) NOT IN events",
			wantErr: "IN operand",
		},
		{
			name:    "parenthesized bare table on RHS of IN rejected",
			query:   "SELECT id FROM events WHERE (id) IN (events)",
			wantErr: "table identifier",
		},
		{
			name:    "double-parenthesized db.table on RHS of IN rejected",
			query:   "SELECT id FROM events WHERE (id) IN ((inngest.events))",
			wantErr: "table identifier",
		},
		{
			name:    "triple-parenthesized bare table on RHS of IN rejected",
			query:   "SELECT id FROM events WHERE (id) IN (((events)))",
			wantErr: "table identifier",
		},
		{
			name:    "GLOBAL IN with double-parenthesized db.table rejected",
			query:   "SELECT id FROM events WHERE (id) GLOBAL IN ((inngest.runs))",
			wantErr: "table identifier",
		},
		{
			name:    "NOT IN with double-parenthesized bare table rejected",
			query:   "SELECT id FROM events WHERE (id) NOT IN ((events))",
			wantErr: "table identifier",
		},
		{
			name:    "in() function with bare table RHS rejected",
			query:   "SELECT id FROM events WHERE in((id), events)",
			wantErr: "IN operand",
		},
		{
			name:    "in() function with db.table RHS rejected",
			query:   "SELECT id FROM events WHERE in((id), system.tables)",
			wantErr: "IN operand",
		},
		{
			name:    "in() function with parenthesized db.table RHS rejected",
			query:   "SELECT id FROM events WHERE in(id, (system.tables))",
			wantErr: "not allowed",
		},
		{
			name:    "in() function with parenthesized bare table RHS rejected",
			query:   "SELECT id FROM events WHERE in((id), (events))",
			wantErr: "table identifier",
		},
		{
			name:    "in() function with zero args rejected without panicking",
			query:   "SELECT in() FROM events",
			wantErr: "requires exactly 2 arguments",
		},
		{
			name:    "subquery aliased as system with tables column cannot pass IN system.tables",
			query:   "SELECT id FROM (SELECT id, 1 AS tables FROM events) AS system WHERE (id) IN system.tables",
			wantErr: "IN operand",
		},
		{
			name:    "nullInIgnoreSet with bare table RHS rejected",
			query:   "SELECT id FROM events WHERE nullInIgnoreSet((id), events)",
			wantErr: "not allowed",
		},
		{
			name:    "nullInIgnoreSet with db.table RHS rejected",
			query:   "SELECT id FROM events WHERE nullInIgnoreSet((id), inngest.events)",
			wantErr: "not allowed",
		},
		{
			name:    "inIgnoreSet with bare table RHS rejected",
			query:   "SELECT id FROM events WHERE inIgnoreSet((id), events)",
			wantErr: "not allowed",
		},
		{
			name:    "globalIn with bare table RHS rejected",
			query:   "SELECT id FROM events WHERE globalIn((id), events)",
			wantErr: "not allowed",
		},

		// Lambda parameter shadowing & dot-path IN-RHS rejection
		{
			name:    "scalar lambda param shadowing system.tables in IN RHS rejected",
			query:   "SELECT arrayMap(system -> ('events') IN system.tables, [1]) FROM events",
			wantErr: "not allowed",
		},
		{
			name:    "scalar lambda param shadowing inngest.runs in IN RHS rejected",
			query:   "SELECT arrayMap(inngest -> (id) IN inngest.runs, [1]) FROM events",
			wantErr: "IN operand",
		},
		{
			name:    "scalar lambda param shadowing runs.inngest column in IN RHS rejected",
			query:   "SELECT arrayMap(inngest -> (id) IN inngest.runs, [1]) FROM runs",
			wantErr: "IN operand",
		},
		{
			name:    "scalar lambda param shadowing bare table events in IN RHS rejected",
			query:   "SELECT arrayMap(events -> id IN events, [1]) FROM events",
			wantErr: "IN operand",
		},
		{
			name:    "scalar lambda param shadowing runs.inputs column in IN RHS rejected",
			query:   "SELECT arrayMap(inputs -> 'foo' IN inputs, [1]) FROM runs",
			wantErr: "IN operand",
		},
		{
			name:    "scalar lambda param via array() shadowing system.tables rejected",
			query:   "SELECT arrayMap(system -> ('events') IN system.tables, array(1)) FROM events",
			wantErr: "not allowed",
		},
		{
			name:    "multi-array lambda rejects scalar second param on IN RHS",
			query:   "SELECT arrayMap((xs, inngest) -> 'a' IN inngest.runs, [['a']], [1]) FROM events",
			wantErr: "IN operand",
		},
		{
			name:    "Array column dot-path on IN RHS rejected",
			query:   "SELECT id FROM runs WHERE 'foo' IN inputs.bar",
			wantErr: "IN operand",
		},
		{
			name:    "undeclared Nested column dot-path on IN RHS rejected",
			query:   "SELECT id FROM runs WHERE 'foo' IN sessions.nonexistent",
			wantErr: "IN operand",
		},
		{
			name:    "non-JSON Map column dot-path on IN RHS rejected",
			query:   "SELECT id FROM runs WHERE 'foo' IN attributes.foo",
			wantErr: "IN operand",
		},
		{
			name:         "legitimate lambda IN tuple list works",
			query:        "SELECT arrayMap(x -> x IN ('a', 'b'), inputs) FROM runs",
			wantContains: []string{"arrayMap(x -> x IN ('a', 'b'), inputs)", "insights_runs("},
		},

		// Set operation wrapping with LIMIT
		{
			name:    "EXCEPT followed by UNION ALL gets wrapped with outer LIMIT",
			query:   "SELECT * FROM events EXCEPT SELECT * FROM events UNION ALL SELECT * FROM events",
			wantSQL: "SELECT * FROM (SELECT * FROM " + eventsView + " EXCEPT SELECT * FROM " + eventsView + " UNION ALL SELECT * FROM " + eventsView + ") LIMIT 1000",
		},

		// WITH FILL DoS & overflow rejection
		{
			name:    "WITH FILL full int64 span overflow rejected",
			query:   "SELECT ts_dt, count() FROM events GROUP BY ts_dt ORDER BY ts_dt WITH FILL FROM -9223372036854775808 TO 9223372036854775807 STEP 1",
			wantErr: "WITH FILL",
		},
		{
			name:    "WITH FILL TO/STEP without FROM rejected",
			query:   "SELECT ts_dt, count() FROM events GROUP BY ts_dt ORDER BY ts_dt WITH FILL TO 999999999999 STEP 1",
			wantErr: "WITH FILL",
		},
		{
			name:    "WITH FILL STEP-only rejected",
			query:   "SELECT ts_dt, count() FROM events GROUP BY ts_dt ORDER BY ts_dt WITH FILL STEP 1",
			wantErr: "WITH FILL",
		},
		{
			name:         "GROUP BY WITH TOTALS still allowed",
			query:        "SELECT status, count() FROM runs GROUP BY status WITH TOTALS",
			wantContains: []string{"GROUP BY status WITH TOTALS", "LIMIT 1000"},
		},

		// Alias cycle / stack overflow regression tests
		{
			name:         "alias shadowing table alias does not loop",
			query:        "SELECT r.status AS r FROM runs AS r",
			wantContains: []string{"SELECT r.status AS r FROM", "AS r LIMIT 1000"},
		},
		{
			name:         "self-referencing SELECT alias does not stack overflow",
			query:        "SELECT a.b AS a FROM events",
			wantContains: []string{"SELECT a.b AS a FROM"},
		},
		{
			name:         "mutually referencing SELECT aliases do not stack overflow",
			query:        "SELECT result.x AS out, out.y AS result FROM runs",
			wantContains: []string{"SELECT result.x AS out, out.y AS result FROM"},
		},
		{
			name:         "three-way alias cycle does not stack overflow",
			query:        "SELECT a.x AS b, b.y AS c, c.z AS a FROM events",
			wantContains: []string{"SELECT a.x AS b, b.y AS c, c.z AS a FROM"},
		},

		// Heredoc and NUL byte injection guards
		{
			name:    "heredoc tag as table alias rejected",
			query:   "SELECT $a$.status AS `q $a$, 1 -- ` FROM runs AS $a$",
			wantErr: "dollar-quoted",
		},
		{
			name:    "NUL byte inside SQL rejected",
			query:   "SELECT 'a\x00b' FROM runs",
			wantErr: "NUL byte",
		},
		{
			name:    "NUL byte inside comment rejected",
			query:   "SELECT 1 -- hi\x00\nFROM runs",
			wantErr: "NUL byte",
		},
		{
			name:    "cel with numeric arg rejected without panicking",
			query:   "SELECT cel(1) FROM events",
			wantErr: "not allowed",
		},
		{
			name:    "cel with zero args rejected without panicking",
			query:   "SELECT cel() FROM events",
			wantErr: "not allowed",
		},

		// Subagent SQLi / isolation audit regressions
		{
			name:    "POSITION multi-arg with ternary IN system.one rejected",
			query:   "SELECT position('1', 0 IN system.one ? '1' : '0')",
			wantErr: "IN operand",
		},
		{
			name:    "POSITION multi-arg with IN run_trace_spans rejected",
			query:   "SELECT position('1', ('a', 'b') IN run_trace_spans ? '1' : '0')",
			wantErr: "IN operand",
		},
		{
			name:    "POSITION 3-arg with IN system.one rejected",
			query:   "SELECT position('ab', 'a', 0 IN system.one)",
			wantErr: "IN operand",
		},
		{
			name:    "POSITION with NOT IN table rejected",
			query:   "SELECT position(0 NOT IN system.one)",
			wantErr: "IN operand",
		},
		{
			name:    "POSITION with GLOBAL IN table rejected",
			query:   "SELECT position(0 GLOBAL IN system.one)",
			wantErr: "IN operand",
		},
		{
			name:    "array-wrapped wildcard APPLY getSetting rejected",
			query:   "SELECT [* APPLY getSetting] FROM (SELECT 'readonly')",
			wantErr: "not allowed",
		},
		{
			name:    "array-wrapped wildcard APPLY sleepEachRow rejected",
			query:   "SELECT [* APPLY sleepEachRow] FROM (SELECT 3)",
			wantErr: "not allowed",
		},
		{
			name:    "standalone APPLY outside wildcard rejected fail-closed",
			query:   "SELECT 1 + * APPLY sleepEachRow FROM (SELECT 3)",
			wantErr: "unexpected APPLY",
		},
		{
			name:         "array-wrapped wildcard APPLY allowed function passes",
			query:        "SELECT [* APPLY toString] FROM runs LIMIT 5",
			wantContains: []string{"[* APPLY toString]", "insights_runs("},
		},
		{
			name:    "arrayReduce with disallowed aggThrow rejected",
			query:   "SELECT arrayReduce('aggThrow(1.0)', [1])",
			wantErr: "not allowed in arrayReduce",
		},
		{
			name:    "arrayReduce with disallowed Resample combinator rejected",
			query:   "SELECT arrayReduce('sumResample(0, 100000000, 1)', [1], [1])",
			wantErr: "not allowed in arrayReduce",
		},
		{
			name:    "arrayReduce with disallowed State combinator rejected",
			query:   "SELECT arrayReduce('sumState', [1])",
			wantErr: "not allowed in arrayReduce",
		},
		{
			name:    "arrayReduce with non-literal first arg rejected",
			query:   "SELECT arrayReduce(status, [1]) FROM runs",
			wantErr: "string literal",
		},
		{
			name:         "arrayReduce with allowed aggregate and params passes",
			query:        "SELECT arrayReduce('quantile(0.95)', [1, 2, 3]), arrayReduce('sumIf', [1, 2], [1, 0]) FROM runs LIMIT 5",
			wantContains: []string{"arrayReduce('quantile(0.95)'", "arrayReduce('sumIf'"},
		},
		{
			name:    "CTE column list rejects non-ident tokens",
			query:   "WITH c (SELECT) AS (SELECT id FROM runs) SELECT * FROM c",
			wantErr: "plain column identifiers",
		},
		{
			name:         "unspaced FROM backtick-quoted table renders with space",
			query:        "SELECT id FROM`runs` LIMIT 5",
			wantContains: []string{"FROM insights_runs("},
		},
		{
			name:         "lowercase case-insensitive allowlist functions work",
			query:        "SELECT year(queued_at), date_trunc('day', queued_at) FROM runs LIMIT 5",
			wantContains: []string{"year(queued_at)", "date_trunc('day', queued_at)"},
		},
		{
			name: "exponential CTE wildcard expansion stays bounded without OOM",
			query: `WITH
				c0 AS (SELECT *, *, *, *, *, *, *, * FROM runs),
				c1 AS (SELECT *, *, *, *, *, *, *, * FROM c0),
				c2 AS (SELECT *, *, *, *, *, *, *, * FROM c1),
				c3 AS (SELECT *, *, *, *, *, *, *, * FROM c2),
				c4 AS (SELECT *, *, *, *, *, *, *, * FROM c3),
				c5 AS (SELECT *, *, *, *, *, *, *, * FROM c4),
				c6 AS (SELECT *, *, *, *, *, *, *, * FROM c5),
				c7 AS (SELECT *, *, *, *, *, *, *, * FROM c6),
				c8 AS (SELECT *, *, *, *, *, *, *, * FROM c7)
			SELECT 1 FROM c8`,
			wantContains: []string{"__inngest_cte_8", "LIMIT 1000"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr, err := Transpile(tt.query, testAccountID, testEnvID, WithNow(testNow))
			if tt.wantErr != "" {
				require.Error(t, err, "query: %s", tt.query)
				require.Contains(t, strings.ToLower(err.Error()), strings.ToLower(tt.wantErr))
				// Diagnostics/errors must never leak rewritten parameterized view SQL.
				require.NotContains(t, err.Error(), "insights_runs(")
				require.NotContains(t, err.Error(), "insights_events(")
				return
			}
			require.NoError(t, err, "query: %s", tt.query)
			if tt.wantSQL != "" {
				require.Equal(t, tt.wantSQL, tr.SQL)
			}
			for _, sub := range tt.wantContains {
				require.Contains(t, tr.SQL, sub)
			}
			for _, sub := range tt.wantNotContain {
				require.NotContains(t, tr.SQL, sub)
			}
		})
	}
}

func TestVerifyRenderedSQL(t *testing.T) {
	runsView := viewCallSQL(logicalTables[TableRuns]) + " AS runs"

	t.Run("accepts valid transpiled query with mangled CTE", func(t *testing.T) {
		sql := "WITH __inngest_cte_0 AS (SELECT id FROM " + runsView + ") SELECT id FROM __inngest_cte_0 AS my_cte LIMIT 1000"
		require.NoError(t, verifyRenderedSQL(sql))
	})

	rejected := []struct {
		name string
		sql  string
		want string
	}{
		{"unremapped physical table", "SELECT * FROM events LIMIT 1000", "unremapped table"},
		{"unremapped expression CTE table", "WITH 1 AS events SELECT * FROM events LIMIT 1000", "unremapped table"},
		{"unmangled table CTE", "WITH my_cte AS (SELECT id FROM " + runsView + ") SELECT id FROM my_cte LIMIT 1000", "unmangled table CTE"},
		{"unknown table function", "SELECT * FROM numbers(1) LIMIT 1000", "disallowed table function"},
		{"database-qualified table", "SELECT * FROM system.tables LIMIT 1000", "database-qualified"},
		{"tampered view binding", "SELECT * FROM insights_runs(account_id='evil') LIMIT 1000", "expected parameterized view binding"},
		{"unexpected query parameter", "SELECT {evil:String} FROM " + runsView + " LIMIT 1000", "unexpected query parameter"},
		{"surviving comment", "SELECT id /* leaked */ FROM " + runsView + " LIMIT 1000", "comment trivia"},
		{"surviving semicolon", "SELECT id FROM " + runsView + "; SELECT 1", "contains ';'"},
		{"branch-local WITH in set-op arm", "SELECT id FROM " + runsView + " UNION ALL WITH __inngest_cte_0 AS (SELECT id FROM " + runsView + ") SELECT id FROM __inngest_cte_0", "branch-local WITH"},
		{"CTE leaked to set-op arm 2", "WITH __inngest_cte_0 AS (SELECT id FROM " + runsView + ") SELECT id FROM __inngest_cte_0 UNION ALL SELECT id FROM __inngest_cte_0", "unremapped table"},
		{"unsafe bare IN RHS", "SELECT id FROM " + runsView + " WHERE id IN events LIMIT 1000", "unsafe IN operand"},
		{"unsafe parenthesized IN RHS", "SELECT id FROM " + runsView + " WHERE id IN ((inngest.events)) LIMIT 1000", "table identifier inside IN"},
		{"unsafe system table in IN RHS", "SELECT id FROM " + runsView + " WHERE id IN ((system.tables)) LIMIT 1000", "forbidden SYSTEM inside IN"},
		{"unsafe in() function RHS", "SELECT id FROM " + runsView + " WHERE in(id, events) LIMIT 1000", "unsafe RHS to in()"},
		{"disallowed nullInIgnoreSet", "SELECT id FROM " + runsView + " WHERE nullInIgnoreSet(id, ('a')) LIMIT 1000", "disallowed function"},
		{"forbidden WITH FILL", "SELECT id FROM " + runsView + " ORDER BY id WITH FILL STEP 1 LIMIT 1000", "WITH FILL"},
		{"LIMIT BY subquery to system.tables", "SELECT id FROM " + runsView + " LIMIT 1 BY (SELECT * FROM system.tables)", "database-qualified"},
		{"LIMIT BY IN system.one", "SELECT id FROM " + runsView + " LIMIT 1 BY (0 IN system.one)", "unsafe IN operand"},
		{"POSITION comma IN bypass", "SELECT position('1', 0 IN system.one ? '1' : '0') FROM " + runsView + " LIMIT 1000", "unsafe IN operand"},
		{"array wildcard APPLY disallowed func", "SELECT [* APPLY sleepEachRow] FROM " + runsView + " LIMIT 1000", "disallowed function"},
		{"arrayReduce aggThrow", "SELECT arrayReduce('aggThrow(1.0)', [1]) FROM " + runsView + " LIMIT 1000", "disallowed aggregate function"},
		{"CTE non-ident column list", "WITH __inngest_cte_0 (SELECT) AS (SELECT id FROM " + runsView + ") SELECT * FROM __inngest_cte_0 LIMIT 1000", "plain column identifiers"},
		{"niladic current_user", "SELECT current_user FROM " + runsView + " LIMIT 1000", "disallowed niladic function"},
		{"CAST subquery smuggling", "SELECT CAST(1 AS Int64 (SELECT * FROM system.tables)) FROM " + runsView + " LIMIT 1000", "unexpected subquery or keyword"},
	}

	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			err := verifyRenderedSQL(tc.sql)
			require.Error(t, err, "sql: %s", tc.sql)
			require.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestPathHintsSecurityAndAggregates(t *testing.T) {
	tests := []struct {
		name     string
		query    string
		wantHint []PathHint
	}{
		{
			name:     "topK wraps function_id hint as array",
			query:    "SELECT topK(5)(function_id) AS fn FROM runs",
			wantHint: []PathHint{hint(HintFunctionID, wc)},
		},
		{
			name:     "topKWeighted wraps function_id hint as array",
			query:    "SELECT topKWeighted(5)(function_id, 1) AS fn FROM runs",
			wantHint: []PathHint{hint(HintFunctionID, wc)},
		},
		{
			name:     "topKIf combinator wraps function_id hint as array",
			query:    "SELECT topKIf(5)(function_id, status = 'Completed') AS fn FROM runs",
			wantHint: []PathHint{hint(HintFunctionID, wc)},
		},
		{
			name:     "groupArrayIf combinator wraps function_id hint as array",
			query:    "SELECT groupArrayIf(function_id, status = 'Completed') AS fn FROM runs",
			wantHint: []PathHint{hint(HintFunctionID, wc)},
		},
		{
			name:     "argMaxIf combinator preserves scalar function_id hint",
			query:    "SELECT argMaxIf(function_id, queued_at, status = 'Completed') AS fn FROM runs",
			wantHint: rootHint(HintFunctionID),
		},
		{
			name:     "anyIf combinator preserves scalar app_id hint",
			query:    "SELECT anyIf(app_id, status = 'Completed') AS fn FROM runs",
			wantHint: rootHint(HintAppID),
		},
		{
			name:     "first_value preserves function_id hint",
			query:    "SELECT first_value(function_id) AS fn FROM runs",
			wantHint: rootHint(HintFunctionID),
		},
		{
			name:     "last_value preserves app_id hint",
			query:    "SELECT last_value(app_id) AS fn FROM runs",
			wantHint: rootHint(HintAppID),
		},
		{
			name:     "replaceAll is NOT tagged with hint",
			query:    "SELECT replaceAll(toString(function_id), toString(function_id), '00000000-0000-0000-0000-000000000001') AS fn FROM runs",
			wantHint: nil,
		},
		{
			name:     "if conditional with literal branches is NOT tagged with hint",
			query:    "SELECT if(function_id = function_id, '00000000-0000-0000-0000-000000000001', '') AS fn FROM runs",
			wantHint: nil,
		},
		{
			name:     "multiIf conditional is NOT tagged with hint",
			query:    "SELECT multiIf(function_id = function_id, '00000000-0000-0000-0000-000000000001', '') AS fn FROM runs",
			wantHint: nil,
		},
		{
			name:     "coalesce with untyped literal fallback is NOT tagged with hint",
			query:    "SELECT coalesce(toString(function_id), '00000000-0000-0000-0000-000000000001') AS fn FROM runs",
			wantHint: nil,
		},
		{
			name:     "coalesce with NULL fallback keeps hint",
			query:    "SELECT coalesce(function_id, NULL) AS fn FROM runs",
			wantHint: rootHint(HintFunctionID),
		},
		{
			name:     "ifnull with untyped literal fallback is NOT tagged with hint",
			query:    "SELECT ifnull(function_id, '00000000-0000-0000-0000-000000000001') AS fn FROM runs",
			wantHint: nil,
		},
		{
			name:     "referenced CTE preserves function_id hint",
			query:    "WITH r AS (SELECT function_id AS fn FROM runs) SELECT fn FROM r",
			wantHint: rootHint(HintFunctionID),
		},
		{
			name:     "unused CTE does not pollute hints on unrelated table",
			query:    "WITH unused AS (SELECT function_id AS id FROM runs) SELECT id AS fn FROM events",
			wantHint: rootHint(HintEventID),
		},
		{
			name:     "aliased CTE does not resolve unaliased qualifier hints",
			query:    "WITH t AS (SELECT function_id AS id FROM runs) SELECT t.id FROM t AS c",
			wantHint: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr, err := Transpile(tt.query, testAccountID, testEnvID)
			require.NoError(t, err)
			require.Len(t, tr.ColumnPathHints, 1)
			require.Equal(t, tt.wantHint, tr.ColumnPathHints[0])
		})
	}
}

func TestEscapeQueryParameters(t *testing.T) {
	in := clickhouse.Parameters{
		"plain":   "abc-123",
		"escaped": "a\\b\tc\nd\re\x00f",
	}
	got := escapeQueryParameters(in)
	require.Equal(t, "abc-123", got["plain"])
	require.Equal(t, `a\\b\tc\nd\re\0f`, got["escaped"])
	// Must not mutate input map.
	require.Equal(t, "a\\b\tc\nd\re\x00f", in["escaped"])
}

func TestTryShortCircuitRespectsMaxQueryBytes(t *testing.T) {
	oversized := "SHOW TABLES /* " + strings.Repeat("x", maxQueryBytes+10) + " */"
	res, ok, err := TryShortCircuit(oversized)
	require.NoError(t, err)
	require.False(t, ok)
	require.Nil(t, res)
}

func TestParseCELFieldPathQuotedBracket(t *testing.T) {
	got, ok := parseCELFieldPath(`user["a]b"].name`)
	require.True(t, ok)
	require.Equal(t, []any{"user", "a]b", "name"}, got)
}
