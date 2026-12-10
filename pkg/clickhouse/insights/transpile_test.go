package insights

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

var (
	testAccountID = uuid.MustParse("11111111-2222-3333-4444-555555555555")
	testEnvID     = uuid.MustParse("aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee")
	testNow       = time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
)

func TestTranspileBasicTablesAndNoV3Suffix(t *testing.T) {
	cases := []struct {
		logical string
		view    string
		hasRID  bool
	}{
		{"runs", "insights_runs", true},
		{"steps", "insights_steps", true},
		{"step_attempts", "insights_step_attempts", true},
		{"extended_trace_spans", "insights_extended_trace_spans", true},
		{"metadata", "insights_metadata", true},
		{"events", "insights_events", false},
	}

	for _, tc := range cases {
		t.Run(tc.logical, func(t *testing.T) {
			tr, err := Transpile("SELECT * FROM "+tc.logical, testAccountID, testEnvID, WithNow(testNow))
			require.NoError(t, err)
			require.Equal(t, tc.logical, tr.PrimaryTable)
			require.Equal(t, []string{tc.logical}, tr.Tables)
			require.True(t, tr.Limited)
			require.Contains(t, tr.SQL, tc.view+"(")
			require.NotContains(t, tr.SQL, "_v3")
			require.Contains(t, tr.SQL, " AS "+tc.logical)
			require.True(t, strings.HasSuffix(tr.SQL, " LIMIT 1000"))

			if tc.hasRID {
				require.Contains(t, tr.SQL, "history_lower_bound_run_id={history_lower_bound_run_id:String}")
				require.Contains(t, tr.SQL, "history_upper_bound_run_id={history_upper_bound_run_id:String}")
			} else {
				require.NotContains(t, tr.SQL, "history_lower_bound_run_id")
			}

			require.Equal(t, testAccountID.String(), tr.Params["account_id"])
			require.Equal(t, testEnvID.String(), tr.Params["env_id"])
			require.Equal(t, "0", tr.Params["history_lower_bound"])
			require.Equal(t, "00000000000000000000000000", tr.Params["history_lower_bound_run_id"])
			require.NotEmpty(t, tr.Params["history_upper_bound"])
			require.Len(t, tr.Params["history_upper_bound_run_id"], 26)
		})
	}
}

func TestTranspileHistoryBoundsOption(t *testing.T) {
	from := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 5, 2, 0, 0, 0, 0, time.UTC)

	tr, err := Transpile("SELECT id FROM runs", testAccountID, testEnvID, WithHistoryBounds(from, to))
	require.NoError(t, err)
	require.Equal(t, "1777593600000", tr.Params["history_lower_bound"])
	require.Equal(t, "1777680000000", tr.Params["history_upper_bound"])
	require.Less(t, tr.Params["history_lower_bound_run_id"], tr.Params["history_upper_bound_run_id"])
	require.Len(t, tr.Params["history_lower_bound_run_id"], 26)
	require.Len(t, tr.Params["history_upper_bound_run_id"], 26)
}

func TestTranspileComplexSQLFeatures(t *testing.T) {
	tests := []struct {
		name           string
		sql            string
		wantTables     []string
		wantPrimary    string
		wantContains   []string
		wantNotContain []string
		wantLimited    bool
	}{
		{
			name:        "explicit alias preserves alias without double AS",
			sql:         "SELECT r.id, r.status FROM runs AS r WHERE r.status = 'Failed' LIMIT 50",
			wantTables:  []string{"runs"},
			wantPrimary: "runs",
			wantContains: []string{
				"FROM insights_runs(",
				") AS r WHERE",
				"LIMIT 50",
			},
			wantNotContain: []string{"AS runs AS r", "LIMIT 1000"},
			wantLimited:    false,
		},
		{
			name:        "implicit alias preserves alias",
			sql:         "SELECT r.id FROM runs r WHERE r.status = 'Completed' LIMIT 10",
			wantTables:  []string{"runs"},
			wantPrimary: "runs",
			wantContains: []string{
				"FROM insights_runs(",
				") r WHERE",
			},
			wantNotContain: []string{"AS runs r"},
			wantLimited:    false,
		},
		{
			name: "standard CTE and chained CTE",
			sql: `WITH failed_runs AS (
				SELECT id, function_slug FROM runs WHERE status = 'Failed'
			), failed_steps AS (
				SELECT s.run_id, s.name FROM steps s INNER JOIN failed_runs fr ON s.run_id = fr.id
			)
			SELECT * FROM failed_steps LIMIT 25`,
			wantTables:  []string{"runs", "steps"},
			wantPrimary: "runs",
			wantContains: []string{
				"FROM insights_runs(",
				"FROM insights_steps(",
				"INNER JOIN failed_runs fr",
				"SELECT * FROM failed_steps LIMIT 25",
			},
			wantLimited: false,
		},
		{
			name: "ClickHouse scalar WITH alias",
			sql: `WITH count() AS total
			SELECT status, total FROM runs GROUP BY status ORDER BY total DESC`,
			wantTables:   []string{"runs"},
			wantPrimary:  "runs",
			wantContains: []string{"WITH count() AS total", "insights_runs(", "LIMIT 1000"},
			wantLimited:  true,
		},
		{
			name:        "multiple JOIN types",
			sql:         "SELECT r.id, s.name, m.level FROM runs r LEFT JOIN steps s ON r.id = s.run_id GLOBAL LEFT ANY JOIN metadata m ON r.id = m.run_id LIMIT 20",
			wantTables:  []string{"runs", "steps", "metadata"},
			wantPrimary: "runs",
			wantContains: []string{
				"insights_runs(",
				"LEFT JOIN insights_steps(",
				"GLOBAL LEFT ANY JOIN insights_metadata(",
			},
			wantLimited: false,
		},
		{
			name:        "ARRAY JOIN and LEFT ARRAY JOIN",
			sql:         "SELECT r.id, ev FROM runs r LEFT ARRAY JOIN r.event_ids AS ev WHERE ev != '' LIMIT 100",
			wantTables:  []string{"runs"},
			wantPrimary: "runs",
			wantContains: []string{
				"FROM insights_runs(",
				"LEFT ARRAY JOIN r.event_ids AS ev",
			},
			wantLimited: false,
		},
		{
			name:        "FROM subquery and WHERE IN subquery",
			sql:         "SELECT sub.id FROM (SELECT id FROM runs WHERE status = 'Failed') AS sub WHERE sub.id IN (SELECT run_id FROM steps WHERE attempt > 1)",
			wantTables:  []string{"runs", "steps"},
			wantPrimary: "runs",
			wantContains: []string{
				"FROM (SELECT id FROM insights_runs(",
				"IN (SELECT run_id FROM insights_steps(",
				"LIMIT 1000",
			},
			wantLimited: true,
		},
		{
			name:        "lambdas and higher-order array/map functions",
			sql:         "SELECT id, arrayFilter(x -> length(x) > 0, event_ids), mapApply((k, v) -> (k, v), attributes) FROM runs LIMIT 5",
			wantTables:  []string{"runs"},
			wantPrimary: "runs",
			wantContains: []string{
				"arrayFilter(x -> length(x) > 0, event_ids)",
				"mapApply((k, v) -> (k, v), attributes)",
			},
			wantLimited: false,
		},
		{
			name:        "double-colon casts and CAST AS parameterized types",
			sql:         "SELECT queued_at::Date, CAST(output AS Nullable(String)), id::FixedString(26), toFloat64(1)::Decimal(18, 4) FROM runs LIMIT 5",
			wantTables:  []string{"runs"},
			wantPrimary: "runs",
			wantContains: []string{
				"queued_at::Date",
				"CAST(output AS Nullable(String))",
				"id::FixedString(26)",
				"toFloat64(1)::Decimal(18, 4)",
			},
			wantLimited: false,
		},
		{
			name:        "dot JSON access, nested sessions columns, and map subscript",
			sql:         "SELECT inputs[1].data.user_id, `sessions.key`, `sessions.id`, attributes['_inngest.app.name'] FROM runs WHERE mapContains(attributes, '_inngest.app.name') LIMIT 10",
			wantTables:  []string{"runs"},
			wantPrimary: "runs",
			wantContains: []string{
				"inputs[1].data.user_id",
				"`sessions.key`",
				"`sessions.id`",
				"attributes['_inngest.app.name']",
			},
			wantLimited: false,
		},
		{
			name:        "aggregate combinators and parametric quantiles",
			sql:         "SELECT function_slug, countIf(status = 'Failed') AS failed, quantile(0.95)(dateDiff('millisecond', started_at, ended_at)) AS p95_ms FROM runs GROUP BY function_slug",
			wantTables:  []string{"runs"},
			wantPrimary: "runs",
			wantContains: []string{
				"countIf(status = 'Failed')",
				"quantile(0.95)(dateDiff('millisecond', started_at, ended_at))",
				"LIMIT 1000",
			},
			wantLimited: true,
		},
		{
			name:        "UNION ALL across logical tables",
			sql:         "SELECT id FROM runs UNION ALL SELECT run_id AS id FROM steps",
			wantTables:  []string{"runs", "steps"},
			wantPrimary: "runs",
			wantContains: []string{
				"insights_runs(",
				"UNION ALL",
				"insights_steps(",
				"LIMIT 1000",
			},
			wantLimited: true,
		},
		{
			name:        "LIMIT BY does not satisfy global LIMIT",
			sql:         "SELECT run_id, name FROM step_attempts ORDER BY attempt DESC LIMIT 1 BY run_id",
			wantTables:  []string{"step_attempts"},
			wantPrimary: "step_attempts",
			wantContains: []string{
				"LIMIT 1 BY run_id LIMIT 1000",
			},
			wantLimited: true,
		},
		{
			name:        "single trailing semicolon is stripped cleanly before LIMIT",
			sql:         "SELECT id FROM events;",
			wantTables:  []string{"events"},
			wantPrimary: "events",
			wantContains: []string{
				"insights_events(",
				"LIMIT 1000",
			},
			wantNotContain: []string{";"},
			wantLimited:    true,
		},
		{
			name:        "EXTRACT and SUBSTRING with FROM inside parens",
			sql:         "SELECT extract(YEAR FROM queued_at), substring(id FROM 1 FOR 4) FROM runs LIMIT 5",
			wantTables:  []string{"runs"},
			wantPrimary: "runs",
			wantContains: []string{
				"extract(YEAR FROM queued_at)",
				"substring(id FROM 1 FOR 4)",
			},
			wantLimited: false,
		},
		{
			name:        "comments are stripped safely from rewritten SQL",
			sql:         "-- leading comment\nSELECT /* block /* nested */ comment */ id # hash comment\nFROM runs /* tail */ LIMIT 5",
			wantTables:  []string{"runs"},
			wantPrimary: "runs",
			wantNotContain: []string{
				"leading comment",
				"block",
				"nested",
				"hash comment",
				"tail",
			},
			wantLimited: false,
		},
		{
			name:        "string literal containing braces is allowed",
			sql:         `SELECT id FROM events WHERE data = '{"account_id":"{not_a_param}"}' LIMIT 5`,
			wantTables:  []string{"events"},
			wantPrimary: "events",
			wantContains: []string{
				`'{"account_id":"{not_a_param}"}'`,
			},
			wantLimited: false,
		},
		{
			name:        "column transformer * EXCEPT (col)",
			sql:         "SELECT * EXCEPT (id) FROM runs LIMIT 10",
			wantTables:  []string{"runs"},
			wantPrimary: "runs",
			wantContains: []string{
				"SELECT * EXCEPT (id) FROM insights_runs(",
				") AS runs LIMIT 10",
			},
			wantLimited: false,
		},
		{
			name:        "column transformer qualified t.* EXCEPT and REPLACE and APPLY",
			sql:         "SELECT r.* EXCEPT (output) REPLACE (upper(status) AS status) APPLY toString FROM runs AS r LIMIT 10",
			wantTables:  []string{"runs"},
			wantPrimary: "runs",
			wantContains: []string{
				"SELECT r.* EXCEPT (output) REPLACE (upper(status) AS status) APPLY toString FROM insights_runs(",
				") AS r LIMIT 10",
			},
			wantLimited: false,
		},
		{
			name:        "column transformer COLUMNS regex and APPLY (fn)",
			sql:         "SELECT COLUMNS('^id') APPLY (toString) FROM runs LIMIT 10",
			wantTables:  []string{"runs"},
			wantPrimary: "runs",
			wantContains: []string{
				"SELECT COLUMNS('^id') APPLY (toString) FROM insights_runs(",
			},
			wantLimited: false,
		},
		{
			name:        "IN with tuple, array literal, and subquery",
			sql:         "SELECT id FROM runs WHERE status IN ('Failed', 'Cancelled') AND app_name NOT IN ['a', 'b'] AND id IN (SELECT run_id FROM steps) LIMIT 10",
			wantTables:  []string{"runs", "steps"},
			wantPrimary: "runs",
			wantContains: []string{
				"insights_runs(",
				"insights_steps(",
			},
			wantLimited: false,
		},
		{
			name:        "POSITION(needle IN haystack) allowed",
			sql:         "SELECT position('a' IN status) FROM runs LIMIT 5",
			wantTables:  []string{"runs"},
			wantPrimary: "runs",
			wantContains: []string{
				"position('a' IN status)",
			},
			wantLimited: false,
		},
		{
			name:        "OFFSET n ROWS and OFFSET n ROW wrapped with outer LIMIT",
			sql:         "SELECT id FROM runs ORDER BY id OFFSET 5 ROWS",
			wantTables:  []string{"runs"},
			wantPrimary: "runs",
			wantContains: []string{
				"SELECT * FROM (SELECT id FROM insights_runs(",
				"OFFSET 5 ROWS) LIMIT 1000",
			},
			wantLimited: true,
		},
		{
			name:        "OFFSET n ROW wrapped with outer LIMIT",
			sql:         "SELECT id FROM runs ORDER BY id OFFSET 1 ROW",
			wantTables:  []string{"runs"},
			wantPrimary: "runs",
			wantContains: []string{
				"SELECT * FROM (SELECT id FROM insights_runs(",
				"OFFSET 1 ROW) LIMIT 1000",
			},
			wantLimited: true,
		},
		{
			name:        "OFFSET n ROWS FETCH NEXT m ROWS ONLY",
			sql:         "SELECT id FROM runs ORDER BY id OFFSET 5 ROWS FETCH NEXT 10 ROWS ONLY",
			wantTables:  []string{"runs"},
			wantPrimary: "runs",
			wantContains: []string{
				"OFFSET 5 ROWS FETCH NEXT 10 ROWS ONLY",
			},
			wantNotContain: []string{"LIMIT 1000"},
			wantLimited:    false,
		},
		{
			name:        "UNION ALL with explicit LIMIT wraps outer LIMIT globally",
			sql:         "SELECT id FROM runs UNION ALL SELECT id FROM runs LIMIT 2",
			wantTables:  []string{"runs"},
			wantPrimary: "runs",
			wantContains: []string{
				"SELECT * FROM (SELECT id FROM insights_runs(",
				"UNION ALL SELECT id FROM insights_runs(",
				"LIMIT 2) LIMIT 2",
			},
			wantLimited: false,
		},
		{
			name:        "LIMIT WITH TIES wraps outer LIMIT globally",
			sql:         "SELECT id FROM runs ORDER BY id LIMIT 1 WITH TIES",
			wantTables:  []string{"runs"},
			wantPrimary: "runs",
			wantContains: []string{
				"SELECT * FROM (SELECT id FROM insights_runs(",
				"LIMIT 1 WITH TIES) LIMIT 1000",
			},
			wantLimited: false,
		},
		{
			name:        "case-sensitive CTE matches exact case",
			sql:         "WITH MyCte AS (SELECT id FROM runs) SELECT * FROM MyCte LIMIT 5",
			wantTables:  []string{"runs"},
			wantPrimary: "runs",
			wantContains: []string{
				"WITH MyCte AS (SELECT id FROM insights_runs(",
				"SELECT * FROM MyCte LIMIT 5",
			},
			wantLimited: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tr, err := Transpile(tc.sql, testAccountID, testEnvID, WithNow(testNow))
			require.NoError(t, err, "sql: %s", tc.sql)
			require.Equal(t, tc.wantTables, tr.Tables)
			require.Equal(t, tc.wantPrimary, tr.PrimaryTable)
			require.Equal(t, tc.wantLimited, tr.Limited)
			for _, sub := range tc.wantContains {
				require.Contains(t, tr.SQL, sub)
			}
			for _, sub := range tc.wantNotContain {
				require.NotContains(t, tr.SQL, sub)
			}
		})
	}
}

func TestTranspileLimitCapping(t *testing.T) {
	t.Run("explicit LIMIT above max is capped with warning", func(t *testing.T) {
		tr, err := Transpile("SELECT id FROM runs LIMIT 5000", testAccountID, testEnvID)
		require.NoError(t, err)
		require.True(t, tr.Limited)
		require.Contains(t, tr.SQL, "LIMIT 1000")
		require.NotContains(t, tr.SQL, "5000")
		require.Len(t, tr.Diagnostics, 1)
		require.Equal(t, DiagnosticWarning, tr.Diagnostics[0].Severity)
		require.Equal(t, "limit-capped", tr.Diagnostics[0].Code)
	})

	t.Run("LIMIT offset, count caps count and preserves offset", func(t *testing.T) {
		tr, err := Transpile("SELECT id FROM runs LIMIT 50, 9999", testAccountID, testEnvID)
		require.NoError(t, err)
		require.True(t, tr.Limited)
		require.Contains(t, tr.SQL, "LIMIT 50, 1000")
		require.Len(t, tr.Diagnostics, 1)
	})

	t.Run("LIMIT count OFFSET offset caps count and preserves offset", func(t *testing.T) {
		tr, err := Transpile("SELECT id FROM runs LIMIT 2500 OFFSET 100", testAccountID, testEnvID)
		require.NoError(t, err)
		require.True(t, tr.Limited)
		require.Contains(t, tr.SQL, "LIMIT 1000 OFFSET 100")
	})

	t.Run("custom WithMaxLimit option", func(t *testing.T) {
		tr, err := Transpile("SELECT id FROM runs LIMIT 200", testAccountID, testEnvID, WithMaxLimit(100))
		require.NoError(t, err)
		require.True(t, tr.Limited)
		require.Contains(t, tr.SQL, "LIMIT 100")
	})
}

func TestTranspileSecurityAndInjectionGuards(t *testing.T) {
	rejected := []struct {
		name string
		sql  string
		want string // substring expected in ValidationError.Message
	}{
		// Empty / malformed
		{"empty query", "", "empty"},
		{"whitespace and comment only", "   -- just a comment\n", "empty"},
		{"unterminated string", "SELECT 'abc FROM runs", "unterminated string"},
		{"unterminated block comment", "SELECT /* oops FROM runs", "unterminated block comment"},
		{"unclosed paren", "SELECT count( FROM runs", "unclosed"},
		{"unmatched rparen", "SELECT 1) FROM runs", "unmatched"},

		// Multi-statements
		{"multi-statement select", "SELECT 1; SELECT 2", "multiple SQL statements"},
		{"multi-statement drop", "SELECT id FROM runs; DROP TABLE runs", "multiple SQL statements"},

		// DDL / DML / admin statements
		{"INSERT", "INSERT INTO runs VALUES (1)", "INSERT"},
		{"ALTER", "ALTER TABLE runs DELETE WHERE 1=1", "ALTER"},
		{"DROP", "DROP TABLE runs", "DROP"},
		{"CREATE", "CREATE TABLE evil (a Int64) ENGINE=Memory", "CREATE"},
		{"TRUNCATE", "TRUNCATE TABLE runs", "TRUNCATE"},
		{"ATTACH", "ATTACH TABLE runs", "ATTACH"},
		{"DETACH", "DETACH TABLE runs", "DETACH"},
		{"EXCHANGE", "EXCHANGE TABLES a AND b", "EXCHANGE"},
		{"RENAME", "RENAME TABLE a TO b", "RENAME"},
		{"SYSTEM", "SYSTEM FLUSH LOGS", "SYSTEM"},
		{"KILL", "KILL QUERY WHERE 1=1", "KILL"},
		{"GRANT", "GRANT ALL ON *.* TO user", "GRANT"},
		{"REVOKE", "REVOKE SELECT ON runs FROM user", "REVOKE"},
		{"SET", "SET readonly = 0", "SET"},
		{"USE", "USE system", "USE"},
		{"OPTIMIZE", "OPTIMIZE TABLE runs FINAL", "OPTIMIZE"},
		{"EXPLAIN", "EXPLAIN SELECT * FROM runs", "EXPLAIN"},
		{"DELETE", "DELETE FROM runs WHERE 1=1", "DELETE"},
		{"UPDATE", "UPDATE runs SET status = 'ok'", "UPDATE"},

		// Forbidden clauses
		{"SETTINGS clause", "SELECT * FROM runs SETTINGS max_execution_time = 0", "SETTINGS"},
		{"SETTINGS after LIMIT", "SELECT * FROM runs LIMIT 10 SETTINGS readonly = 0", "SETTINGS"},
		{"FORMAT clause", "SELECT * FROM runs FORMAT JSONEachRow", "FORMAT"},
		{"FORMAT after LIMIT", "SELECT * FROM runs LIMIT 10 FORMAT TabSeparated", "FORMAT"},
		{"INTO OUTFILE", "SELECT * FROM runs INTO OUTFILE '/tmp/pwn'", "INTO"},
		{"INTO OUTFILE in subquery", "SELECT * FROM (SELECT * FROM runs INTO OUTFILE '/tmp/x')", "INTO"},

		// ClickHouse query parameter spoofing ({...})
		{"parameter spoofing account_id", "SELECT {account_id:String} FROM runs", "query parameters"},
		{"parameter spoofing in WHERE", "SELECT * FROM runs WHERE id = {env_id:String}", "query parameters"},
		{"parameter spoofing bare brace", "SELECT * FROM runs WHERE 1 = {x:Int64}", "query parameters"},

		// Dollar-quoted heredoc smuggling
		{"dollar heredoc", "SELECT $$hello$$ FROM runs", "dollar-quoted"},
		{"tagged dollar heredoc", "SELECT $tag$hello$tag$ FROM runs", "dollar-quoted"},

		// Table access controls
		{"system.tables", "SELECT * FROM system.tables", "database-qualified"},
		{"system.processes in subquery", "SELECT * FROM runs WHERE id IN (SELECT query_id FROM system.processes)", "database-qualified"},
		{"inngest.runs physical table", "SELECT * FROM inngest.runs", "database-qualified"},
		{"direct physical table open_runs", "SELECT * FROM open_runs", "unknown table"},
		{"direct view insights_runs", "SELECT * FROM insights_runs", "unknown table"},
		{"direct view call insights_runs(...)", "SELECT * FROM insights_runs(account_id='evil')", "table function"},
		{"unknown table in JOIN", "SELECT * FROM runs JOIN secret_table ON runs.id = secret_table.id", "unknown table"},
		{"unknown table in CTE", "WITH a AS (SELECT * FROM system.users) SELECT * FROM a", "database-qualified"},
		{"recursive CTE", "WITH RECURSIVE r AS (SELECT 1 UNION ALL SELECT 2 FROM r) SELECT * FROM r", "recursive CTE"},
		{"self-referencing CTE", "WITH a AS (SELECT * FROM a) SELECT * FROM a", "unknown table"},

		// Disallowed table functions & system functions
		{"table function file()", "SELECT * FROM file('/etc/passwd')", "table function"},
		{"table function url()", "SELECT * FROM url('http://169.254.169.254/')", "table function"},
		{"table function s3()", "SELECT * FROM s3('https://bucket/key')", "table function"},
		{"table function remote()", "SELECT * FROM remote('127.0.0.1', system.tables)", "table function"},
		{"table function cluster()", "SELECT * FROM cluster('default', system.tables)", "table function"},
		{"table function numbers()", "SELECT * FROM numbers(1000000)", "table function"},
		{"table function zeros()", "SELECT * FROM zeros(1000000)", "table function"},
		{"table function generateRandom()", "SELECT * FROM generateRandom('a Int64')", "table function"},
		{"table function odbc()", "SELECT * FROM odbc('dsn', 'db', 'tbl')", "table function"},
		{"table function jdbc()", "SELECT * FROM jdbc('dsn', 'db', 'tbl')", "table function"},
		{"table function executable()", "SELECT * FROM executable('id', 'TabSeparated', 's String')", "table function"},
		{"table function mysql()", "SELECT * FROM mysql('host', 'db', 'tbl', 'u', 'p')", "table function"},
		{"table function postgresql()", "SELECT * FROM postgresql('host', 'db', 'tbl', 'u', 'p')", "table function"},
		{"table function format()", "SELECT * FROM format('JSONEachRow', '{\"a\":1}')", "table function"},
		{"table function input()", "SELECT * FROM input('a Int64')", "table function"},
		{"table function dictionary()", "SELECT * FROM dictionary('my_dict')", "table function"},
		{"scalar function format()", "SELECT format('{}', id) FROM runs", "not allowed"},
		{"scalar function getSetting()", "SELECT getSetting('readonly') FROM runs", "not allowed"},
		{"scalar function currentUser()", "SELECT currentUser() FROM runs", "not allowed"},
		{"scalar function version()", "SELECT version() FROM runs", "not allowed"},
		{"scalar function sleep()", "SELECT sleep(3) FROM runs", "not allowed"},
		{"scalar function file() in SELECT", "SELECT file('/etc/passwd') FROM runs", "not allowed"},
		{"backtick-quoted disallowed func", "SELECT `getSetting`('readonly') FROM runs", "not allowed"},
		{"qualified function call", "SELECT system.version() FROM runs", "qualified function"},

		// Comment tricks
		{"comment splitting keyword", "SE/**/LECT * FROM runs", "expected SELECT or WITH"},
		{"comment hiding SETTINGS", "SELECT * FROM runs /* safe */ SETTINGS max_execution_time=0", "SETTINGS"},
		{"comment hiding DROP after semicolon", "SELECT 1 /* ok */; -- hi\nDROP TABLE runs", "multiple SQL statements"},
		{"nested block comment hiding table", "SELECT * FROM /* outer /* inner */ still comment */ system.tables", "database-qualified"},

		// Non-literal LIMIT
		{"expression LIMIT", "SELECT id FROM runs LIMIT 1000 * 1000", "unexpected token"},
		{"string LIMIT", "SELECT id FROM runs LIMIT '10'", "non-negative integer"},

		// Review 2 Critical & Major Security Regressions
		{"* EXCEPT (SELECT) bypass against physical table", "SELECT * EXCEPT (SELECT) FROM run_trace_spans", "unknown table"},
		{"* EXCEPT (SELECT) bypass against system.tables", "SELECT * EXCEPT (SELECT) FROM system.tables", "database-qualified"},
		{"* EXCEPT (SELECT) against logical table rejected", "SELECT * EXCEPT (SELECT) FROM runs", "plain column identifiers"},
		{"empty SELECT subquery rejected", "SELECT (SELECT) FROM runs", "empty"},
		{"trailing FROM after parenthesized SELECT rejected", "(SELECT 1) FROM run_trace_spans", "unexpected FROM"},
		{"* APPLY disallowed function", "SELECT * APPLY sleepEachRow FROM (SELECT 2 AS x)", "not allowed"},
		{"* APPLY parenthesized disallowed function", "SELECT * APPLY (sleepEachRow) FROM (SELECT 2 AS x)", "not allowed"},
		{"* APPLY lambda with disallowed function", "SELECT * APPLY (x -> sleepEachRow(x)) FROM (SELECT 2 AS x)", "not allowed"},
		{"* REPLACE with subquery to physical table", "SELECT * REPLACE ((SELECT count() FROM run_trace_spans) AS id) FROM runs", "unknown table"},
		{"* REPLACE with disallowed function", "SELECT * REPLACE (sleep(1) AS id) FROM runs", "not allowed"},
		{"COLUMNS APPLY disallowed function", "SELECT COLUMNS('^id') APPLY sleepEachRow FROM runs", "not allowed"},
		{"CTE colliding with logical table case-insensitively", "WITH RUNS AS (SELECT 1) SELECT * FROM runs", "reserved table"},
		{"CTE colliding with logical table exact case", "WITH runs AS (SELECT 1) SELECT * FROM runs", "reserved table"},
		{"CTE colliding with physical table", "WITH Run_Trace_Spans AS (SELECT 1) SELECT * FROM Run_Trace_Spans", "reserved table"},
		{"CTE colliding with insights view prefix", "WITH insights_runs AS (SELECT 1) SELECT * FROM insights_runs", "reserved table"},
		{"CTE case-sensitivity mismatch rejected", "WITH my_cte AS (SELECT 1) SELECT * FROM MY_CTE", "unknown table"},
		{"FROM-first subquery in SELECT", "SELECT (FROM system.tables SELECT count())", "FROM is not allowed"},
		{"FROM-first nested paren subquery", "SELECT ((FROM system.tables SELECT count()))", "FROM is not allowed"},
		{"FROM-first subquery in WHERE IN", "SELECT id FROM runs WHERE id IN (FROM run_trace_spans SELECT run_id)", "FROM is not allowed"},
		{"FROM-first subquery in EXISTS", "SELECT id FROM runs WHERE EXISTS (FROM run_trace_spans SELECT 1)", "FROM is not allowed"},
		{"FROM-first subquery in FROM", "SELECT * FROM (FROM system.tables SELECT 1)", "FROM is not allowed"},
		{"FROM-first subquery in CTE", "WITH c AS (FROM system.tables SELECT 1) SELECT * FROM c", "FROM is not allowed"},
		{"EXPLAIN inside expression parens", "SELECT (EXPLAIN SELECT 1)", "EXPLAIN is not allowed"},
		{"SHOW inside expression parens", "SELECT (SHOW TABLES)", "SHOW is not allowed"},
		{"CAST alias comma subquery bypass", "SELECT CAST(1 AS a, (SELECT count() FROM run_trace_spans)) FROM runs", "unknown table"},
		{"CAST alias comma wrapped subquery bypass", "SELECT CAST(1 AS a, assumeNotNull((SELECT count() FROM run_trace_spans))) FROM runs", "unknown table"},
		{"CAST alias comma disallowed func bypass", "SELECT CAST(1 AS a, sleep(3)) FROM runs", "not allowed"},
		{"IN bare table oracle", "SELECT 0 IN system.one", "IN operand"},
		{"NOT IN bare table oracle", "SELECT 0 NOT IN system.one", "IN operand"},
		{"GLOBAL IN bare table oracle", "SELECT 0 GLOBAL IN system.one", "IN operand"},
		{"IN parenthesized table oracle", "SELECT 0 IN (system.one)", "not allowed"},
		{"IN double-parenthesized table oracle", "SELECT 0 IN ((system.one))", "not allowed"},
		{"IN parenthesized db.table oracle", "SELECT 0 IN (inngest.runs)", "table identifier"},
		{"IN physical table name", "SELECT 0 IN run_trace_spans", "IN operand"},
		{"IN parenthesized physical table name", "SELECT 0 IN (run_trace_spans)", "table identifier"},
		{"functional in() table oracle", "SELECT in(0, system.one)", "IN operand"},
		{"functional notIn() table oracle", "SELECT notIn(0, system.one)", "IN operand"},
		{"functional nullIn() table oracle", "SELECT nullIn(0, system.one)", "IN operand"},
		{"SELECT TOP n rejected", "SELECT TOP 5 id FROM runs", "TOP is not supported; use LIMIT"},
		{"SELECT DISTINCT TOP n rejected", "SELECT DISTINCT TOP 5 id FROM runs", "TOP is not supported; use LIMIT"},
		{"removed cel() function rejected", "SELECT cel('true') FROM runs", "not allowed"},
	}

	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Transpile(tc.sql, testAccountID, testEnvID)
			require.Error(t, err, "expected query to be rejected: %s", tc.sql)
			var verr *ValidationError
			require.True(t, errors.As(err, &verr), "expected *ValidationError, got %T: %v", err, err)
			require.Contains(t, strings.ToLower(verr.Message), strings.ToLower(tc.want))
			diag := verr.Diagnostic()
			require.Equal(t, DiagnosticError, diag.Severity)
			require.NotEmpty(t, diag.Message)
		})
	}
}

func TestTranspileOuterColumnPathHints(t *testing.T) {
	t.Run("explicit column projection carries hints positionally", func(t *testing.T) {
		tr, err := Transpile("SELECT id, app_id, function_slug, status, event_ids FROM runs", testAccountID, testEnvID)
		require.NoError(t, err)
		require.Len(t, tr.ColumnPathHints, 5)
		require.Equal(t, HintRunID, rootHintOf(tr.ColumnPathHints[0]))
		require.Equal(t, HintAppID, rootHintOf(tr.ColumnPathHints[1]))
		require.Equal(t, HintFunctionID, rootHintOf(tr.ColumnPathHints[2]))
		require.Equal(t, HintNone, rootHintOf(tr.ColumnPathHints[3]))
		require.Len(t, tr.ColumnPathHints[4], 1)
		require.Equal(t, HintEventID, tr.ColumnPathHints[4][0].Hint)
		require.True(t, tr.ColumnPathHints[4][0].Path[0].Wildcard)
	})

	t.Run("SELECT * sets wildcard table and full column hints", func(t *testing.T) {
		tr, err := Transpile("SELECT * FROM events", testAccountID, testEnvID)
		require.NoError(t, err)
		require.Equal(t, "events", tr.wildcardTable)
		require.Len(t, tr.ColumnPathHints, 8)
		require.Equal(t, HintEventID, rootHintOf(tr.ColumnPathHints[0]))
	})
}

func TestTranspileReReviewHardening(t *testing.T) {
	rejected := []struct {
		name string
		sql  string
	}{
		{"in_aliased_system_table", "SELECT 1 IN (`system`.`one` AS x)"},
		{"in_aliased_bare_table", "SELECT 0 IN (one AS x)"},
		{"nullIn_aliased_table", "SELECT nullIn(0, (events_lookup AS x))"},
		{"not_in_aliased_table", "SELECT 0 NOT IN (system.one AS x)"},
		{"niladic_current_user", "SELECT current_user"},
		{"niladic_current_database", "SELECT current_database"},
		{"niladic_user", "SELECT user"},
		{"niladic_session_user", "SELECT SESSION_USER"},
		{"niladic_current_schema", "SELECT CURRENT_SCHEMA"},
		{"prewhere_rejected", "SELECT id FROM runs PREWHERE status = 'Completed'"},
		{"limit_offset_rows_rejected", "SELECT id FROM runs LIMIT 5 OFFSET 1 ROWS"},
		{"standalone_fetch_rejected", "SELECT id FROM runs FETCH FIRST 5 ROWS ONLY"},
		{"cte_shadowing_goose_db_version", "WITH goose_db_version AS (SELECT 1) SELECT * FROM goose_db_version"},
	}

	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Transpile(tc.sql, testAccountID, testEnvID)
			require.Error(t, err, "expected query to be rejected: %s", tc.sql)
		})
	}

	t.Run("in_tuple_constructor_allowed", func(t *testing.T) {
		tr, err := Transpile("SELECT id FROM runs WHERE id IN tuple('a', 'b')", testAccountID, testEnvID)
		require.NoError(t, err)
		require.Contains(t, tr.SQL, "tuple('a', 'b')")
	})

	t.Run("union_both_branches_limited_uses_max_limit_not_last_branch", func(t *testing.T) {
		tr, err := Transpile("SELECT id FROM runs LIMIT 1 UNION ALL SELECT id FROM runs LIMIT 1", testAccountID, testEnvID)
		require.NoError(t, err)
		require.True(t, strings.HasSuffix(tr.SQL, "LIMIT 1000"), "SQL=%s", tr.SQL)
	})

	t.Run("union_only_last_branch_limited_caps_globally", func(t *testing.T) {
		tr, err := Transpile("SELECT id FROM runs UNION ALL SELECT id FROM runs LIMIT 1", testAccountID, testEnvID)
		require.NoError(t, err)
		require.True(t, strings.HasSuffix(tr.SQL, "LIMIT 1"), "SQL=%s", tr.SQL)
	})

	t.Run("union_huge_limit_clamps_to_max_limit", func(t *testing.T) {
		tr, err := Transpile("SELECT id FROM runs UNION ALL SELECT id FROM runs LIMIT 9999999999999", testAccountID, testEnvID)
		require.NoError(t, err)
		require.True(t, strings.HasSuffix(tr.SQL, "LIMIT 1000"), "SQL=%s", tr.SQL)
	})
}
