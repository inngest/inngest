package insights_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/duckdb/insights"
	"github.com/stretchr/testify/require"
)

// TestCheckRenderedSQLAcceptsEveryGoldenFixture pins that the post-render
// guard never rejects anything Transpile itself produces: every golden
// fixture that transpiles must pass it.
func TestCheckRenderedSQLAcceptsEveryGoldenFixture(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()

	files, err := filepath.Glob(filepath.Join("testdata", "queries", "*.sql"))
	require.NoError(t, err)
	require.NotEmpty(t, files)

	checked := 0
	for _, f := range files {
		src, err := os.ReadFile(f)
		require.NoError(t, err)
		tr, err := insights.Transpile(string(src), uuid.New(), uuid.New())
		if err != nil {
			continue // a rejection fixture
		}
		require.NoError(t, insights.CheckRenderedSQL(context.Background(), db, tr.SQL), f)
		checked++
	}
	require.Greater(t, checked, 30)
}

func TestCheckRenderedSQLAcceptsTranspiledShapes(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()

	for _, q := range []string{
		"SELECT count(*) FROM runs",
		"SELECT count(*) OVER (PARTITION BY app_id), sum(1) FILTER (WHERE true) FROM runs",
		"SELECT [1, 2], {'a': 1}, queued_at + INTERVAL 1 DAY, [x FOR x IN [1, 2] IF x > 1] FROM runs",
		"SELECT status SIMILAR TO 'C.*', status ILIKE 'c%', status GLOB 'C*', status NOT LIKE 'x' FROM runs",
		"WITH c AS (SELECT run_id FROM runs) SELECT * FROM c WHERE run_id IN (SELECT run_id FROM c)",
		"SELECT r.run_id FROM runs r JOIN events e ON e.id = r.run_id UNION ALL SELECT run_id FROM steps",
		"SELECT (SELECT max(queued_at) FROM runs) AS m, strftime(now(), '%Y') AS y",
	} {
		tr, err := insights.Transpile(q, uuid.New(), uuid.New())
		require.NoError(t, err, q)
		require.NoError(t, insights.CheckRenderedSQL(context.Background(), db, tr.SQL), q)
	}
}

// TestCheckRenderedSQLRejectsWhatTranspileNeverProduces covers hand-written
// SQL standing in for a renderer gap: each would reach DuckDB if it slipped
// past validate.
func TestCheckRenderedSQLRejectsWhatTranspileNeverProduces(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()

	for q, want := range map[string]string{
		"SELECT getenv('HOME')":                                           `function "getenv"`,
		"SELECT content FROM read_text('/etc/hosts')":                     `function "read_text"`,
		"SELECT * FROM query('SELECT * FROM inngest.runs')":               `function "query"`,
		"SELECT current_setting('enable_external_access')":                `function "current_setting"`,
		"SELECT * FROM inngest.runs":                                      `table "runs"`,
		"SELECT * FROM runs":                                              `table "runs"`,
		"WITH __inngest_runs AS (SELECT * FROM inngest_local.insights_runs(?, ?)) SELECT * FROM __inngest_runs r, inngest.runs": `table "runs"`,
		"SELECT * FROM inngest_local.insights_runs(?, ?)":                                                                       `table function "insights_runs"`,
		"SELECT * FROM inngest_local.insights_runs('victim-acct', 'victim-env')":                                                `table function "insights_runs"`,
		"WITH __inngest_runs AS (SELECT * FROM inngest_local.insights_runs('victim-acct', 'victim-env')) SELECT * FROM __inngest_runs": "invalid tenant parameter",
		"WITH __inngest_runs AS (SELECT * FROM inngest_local.insights_runs(chr(97), chr(98))) SELECT * FROM __inngest_runs":            "invalid tenant parameter",
		"WITH __inngest_runs AS (SELECT * FROM inngest_local.insights_runs($1, $1)) SELECT * FROM __inngest_runs":                      "invalid tenant parameter",
		"WITH __inngest_runs AS (SELECT * FROM inngest_local.insights_runs(?)) SELECT * FROM __inngest_runs":                           "without tenant parameters",
		"WITH __inngest_runs AS (SELECT * FROM inngest_local.insights_runs(?, ?)) SELECT $1 FROM __inngest_runs":                       "unexpected parameter",
		"WITH __inngest_runs AS (SELECT * FROM inngest_local.insights_runs(?, ?)) SELECT ? FROM __inngest_runs":                        "unexpected parameter",
		"SELECT ?":                                                        "unexpected parameter",
		"SELECT $1":                                                       "unexpected parameter",
		"SELECT $foo":                                                     "unexpected parameter",
		"SELECT inngest_local.insights_runs(?, ?)":                        `function "inngest_local.insights_runs"`,
		"SELECT main.abs(1)":                                              `function "main.abs"`,
		"SELECT 1; SELECT 2":                                              "2 statements",
		"SELECT * FROM (SELECT * FROM glob('/etc/*'))":                    `function "glob"`,
		"SELECT (SELECT getenv('USER'))":                                  `function "getenv"`,
		"SELECT * FROM range(10)":                                         `table function "range"`,
		"SUMMARIZE inngest.runs":                                          "",
	} {
		err := insights.CheckRenderedSQL(context.Background(), db, q)
		require.Error(t, err, q)
		if want != "" {
			require.ErrorContains(t, err, want, q)
		}
	}
}

// TestExecuteSandboxBlocksFileAndEnvAccess proves that even with the
// post-render guard off — i.e. a query that got past every check this
// package has — DuckDB itself refuses file and environment access on the
// sandboxed handle (driver.Options.RestrictExternalAccess, as
// devserver's setupDualWrite opens it).
func TestExecuteSandboxBlocksFileAndEnvAccess(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()

	secret := filepath.Join(t.TempDir(), "secret.txt")
	require.NoError(t, os.WriteFile(secret, []byte("secret"), 0o600))

	queries := []string{
		"SELECT getenv('HOME') AS v;",
		"SELECT content FROM read_text('" + secret + "');",
		"SELECT * FROM read_csv('" + secret + "');",
		"SELECT * FROM glob('" + filepath.Dir(secret) + "/*');",
	}

	// With the guard on, Execute rejects each before DuckDB runs it.
	for _, q := range queries {
		_, err := insights.Execute(context.Background(), db, &insights.TranspileResult{SQL: q})
		var eerr *insights.ExecutionError
		require.ErrorAs(t, err, &eerr, q)
		require.Contains(t, err.Error(), "not allowed", q)
	}

	// With it off, DuckDB's own sandbox still refuses.
	insights.DisableRenderedSQLGuard(t)
	for _, q := range queries {
		_, err := insights.Execute(context.Background(), db, &insights.TranspileResult{SQL: q})
		require.Error(t, err, q)
		require.True(t, strings.Contains(err.Error(), "disabled through configuration") ||
			strings.Contains(err.Error(), "disabled by configuration"), "%s: %v", q, err)
	}
}

// TestTranspileInjectionDefenses covers injection shapes from the ClickHouse
// insights audit (monorepo#9837) plus DuckDB-specific operator-comment
// smuggling: every disallowed shape is rejected at Transpile, and any
// accepted quoted identifier stays safely quoted under CheckRenderedSQL.
func TestTranspileInjectionDefenses(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()

	rejected := []struct {
		name  string
		query string
	}{
		{
			name:  "operator comment smuggling raw table",
			query: `SELECT 1 !/* '*/ UNION SELECT 1 FROM inngest.runs --' FROM runs`,
		},
		{
			name:  "operator comment smuggling tenant macro",
			query: `SELECT 1 !/* '*/ UNION SELECT 1 FROM inngest_local.insights_runs(chr(97), chr(98)) --' FROM runs`,
		},
		{
			name:  "heredoc tag as table alias",
			query: `SELECT $a$.status AS "q $a$, 1 -- " FROM runs AS $a$`,
		},
		{
			name:  "EXCEPT arm with disallowed function",
			query: `SELECT run_id FROM runs EXCEPT SELECT getenv('HOME') FROM runs`,
		},
		{
			name:  "INTERSECT arm with unknown table",
			query: `SELECT run_id FROM runs INTERSECT SELECT run_id FROM inngest.runs`,
		},
		{
			name:  "EXCEPT arm with parameter",
			query: `SELECT run_id FROM runs EXCEPT SELECT $1 FROM runs`,
		},
		{
			name:  "INTERSECT arm with anonymous parameter",
			query: `SELECT run_id FROM runs INTERSECT SELECT run_id FROM runs WHERE status = ?`,
		},
	}
	for _, tt := range rejected {
		t.Run(tt.name, func(t *testing.T) {
			_, err := insights.Transpile(tt.query, uuid.New(), uuid.New())
			require.Error(t, err, tt.query)
		})
	}

	// `--` after an operator starts a comment (never part of the operator),
	// so `1 !-- 'x' FROM runs` parses as `SELECT 1!` with no comment in the
	// rendered SQL.
	tr, err := insights.Transpile(`SELECT 1 !-- 'x' FROM runs`, uuid.New(), uuid.New())
	require.NoError(t, err)
	require.Equal(t, "SELECT 1! LIMIT 1000", tr.SQL)

	// Quoted aliases with special characters (including @, \, $, quotes) are
	// double-quoted by parser.Write and pass DuckDB's own CheckRenderedSQL.
	accepted := []string{
		`SELECT run_id AS "@__param_0" FROM runs`,
		`SELECT run_id AS "a\" FROM runs`,
		`SELECT run_id AS "$a$" FROM runs`,
		`SELECT run_id FROM runs WHERE status = 'x' EXCEPT SELECT run_id FROM runs WHERE status = '@__param_0'`,
		`SELECT run_id FROM runs WHERE status = 'x' INTERSECT SELECT run_id FROM runs WHERE status = '@__param_0'`,
	}
	for _, q := range accepted {
		tr, err := insights.Transpile(q, uuid.New(), uuid.New())
		require.NoError(t, err, q)
		require.NoError(t, insights.CheckRenderedSQL(context.Background(), db, tr.SQL), q)
	}
}
