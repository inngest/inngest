package apiv2

import (
	"context"
	"database/sql"
	"os/exec"
	"testing"

	"github.com/inngest/inngest/pkg/duckdb/icebergcatalog/icebergtest"

	"github.com/google/uuid"
	chdriver "github.com/inngest/inngest/pkg/clickhouse/driver"
	"github.com/inngest/inngest/pkg/db/duckdb"
	"github.com/inngest/inngest/pkg/duckdb/driver"
	"github.com/inngest/inngest/pkg/duckdb/insights"
	apiv2 "github.com/inngest/inngest/proto/gen/api/v2"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// newTestDuckDB duplicates pkg/coreapi/graph/resolvers/insights_integration_test.go's
// unexported helper of the same name/shape (itself a duplicate of
// pkg/cqrs/duckdbquery/testutil_test.go's, see that file's own comment) --
// redefined here because it's a different package.
func newTestDuckDB(t *testing.T) (*sql.DB, func()) {
	t.Helper()
	binPath, err := exec.LookPath("duckdb")
	if err != nil {
		t.Skip("duckdb binary not found on PATH; skipping")
	}
	db, err := driver.Open(t.Context(), driver.Options{
		BinaryPath: binPath,
		DBFile:     ":memory:",
		Iceberg:    icebergtest.Start(t),
	})
	if err != nil {
		t.Fatalf("opening duckdb: %v", err)
	}
	if err := duckdb.Migrate(t.Context(), db, duckdb.ModeRawLake, duckdb.WithBucketAtDefault()); err != nil {
		t.Fatalf("migrating duckdb: %v", err)
	}
	return db, func() { _ = db.Close() }
}

func TestQueryInsights_RequiresDuckDB(t *testing.T) {
	service := NewService(ServiceOptions{})

	resp, err := service.QueryInsights(context.Background(), &apiv2.QueryInsightsRequest{Query: "SELECT run_id FROM runs"})

	require.Nil(t, resp)
	require.Equal(t, codes.Unimplemented, status.Code(err))
	require.ErrorContains(t, err, "Insights requires dual-write")
}

func TestQueryInsights_ShowTablesShortCircuit(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()
	service := NewService(ServiceOptions{DuckDB: db})

	resp, err := service.QueryInsights(context.Background(), &apiv2.QueryInsightsRequest{Query: "SHOW TABLES"})

	require.NoError(t, err)
	require.Empty(t, resp.Data.Diagnostics)
	require.Len(t, resp.Data.Columns, 2)
	require.Equal(t, "name", resp.Data.Columns[0].Name)
	require.Len(t, resp.Data.Rows, 6)
	require.NotNil(t, resp.Metadata.FetchedAt)
}

func TestQueryInsights_ValidationRejection(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()
	service := NewService(ServiceOptions{DuckDB: db})

	resp, err := service.QueryInsights(context.Background(), &apiv2.QueryInsightsRequest{Query: "SELECT * FROM nonexistent_table"})

	require.NoError(t, err)
	require.Empty(t, resp.Data.Columns)
	require.Empty(t, resp.Data.Rows)
	require.Len(t, resp.Data.Diagnostics, 1)
	require.Equal(t, apiv2.InsightsDiagnosticSeverity_ERROR, resp.Data.Diagnostics[0].Severity)
	require.Equal(t, "validation-error", resp.Data.Diagnostics[0].Code)
	require.NotEmpty(t, resp.Data.Diagnostics[0].Message)
	require.NotNil(t, resp.Data.Diagnostics[0].Position)
	require.Equal(t, "nonexistent_table", resp.Data.Diagnostics[0].Position.Context)
}

func TestQueryInsights_ParseErrorReturnsError(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()
	service := NewService(ServiceOptions{DuckDB: db})

	resp, err := service.QueryInsights(context.Background(), &apiv2.QueryInsightsRequest{Query: "SELECT run_id FROM runs; SELECT run_id FROM runs;"})

	require.Nil(t, resp)
	require.Error(t, err)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestQueryInsights_ExecutesRealQuery(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()
	service := NewService(ServiceOptions{DuckDB: db})

	resp, err := service.QueryInsights(context.Background(), &apiv2.QueryInsightsRequest{Query: "SELECT run_id FROM runs"})

	require.NoError(t, err)
	// addDefaultLimit's own non-fatal diagnostic (no LIMIT given, capped at
	// 1000 rows) rides along on a successful query too, via tr.Diagnostics --
	// confirms QueryInsights carries those through, not just fatal ones.
	require.Len(t, resp.Data.Diagnostics, 1)
	require.Equal(t, apiv2.InsightsDiagnosticSeverity_INFO, resp.Data.Diagnostics[0].Severity)
	require.Equal(t, "default-limit-applied", resp.Data.Diagnostics[0].Code)
	require.Len(t, resp.Data.Columns, 1)
	require.Equal(t, "run_id", resp.Data.Columns[0].Name)
	require.Equal(t, apiv2.InsightsOutputColumnType_STRING, resp.Data.Columns[0].Type)
	require.Empty(t, resp.Data.Rows)
}

func TestListInsightsTables(t *testing.T) {
	// Static registry -- works without dual-write enabled and defaults to the
	// backwards-compatible DuckDB schema when ClickHouse is not configured.
	service := NewService(ServiceOptions{})

	resp, err := service.ListInsightsTables(context.Background(), &apiv2.ListInsightsTablesRequest{})

	require.NoError(t, err)
	require.NotNil(t, resp.Metadata.FetchedAt)
	require.Len(t, resp.Data, 6)

	names := make([]string, len(resp.Data))
	for i, tbl := range resp.Data {
		names[i] = tbl.Name
	}
	require.ElementsMatch(t, []string{"runs", "events", "metadata", "extended_trace_spans", "steps", "step_attempts"}, names)
}

func TestListInsightsTables_RunsTableColumns(t *testing.T) {
	// Default (neither backend configured) preserves backwards-compatible DuckDB schema.
	service := NewService(ServiceOptions{})

	resp, err := service.ListInsightsTables(context.Background(), &apiv2.ListInsightsTablesRequest{})
	require.NoError(t, err)

	var runs *apiv2.InsightsTable
	for _, tbl := range resp.Data {
		if tbl.Name == "runs" {
			runs = tbl
		}
	}
	require.NotNil(t, runs)
	require.NotEmpty(t, runs.Description)
	require.NotEmpty(t, runs.Columns)
	require.Equal(t, "run_id", runs.Columns[0].Name)
	require.Equal(t, "STRING", runs.Columns[0].Type)
	require.NotEmpty(t, runs.Columns[0].Description)

	// When ClickHouse is configured, ListInsightsTables serves the ClickHouse schema.
	chService := NewService(ServiceOptions{ClickHouse: &chdriver.Handle{}})
	chResp, err := chService.ListInsightsTables(context.Background(), &apiv2.ListInsightsTablesRequest{})
	require.NoError(t, err)

	var chRuns *apiv2.InsightsTable
	for _, tbl := range chResp.Data {
		if tbl.Name == "runs" {
			chRuns = tbl
		}
	}
	require.NotNil(t, chRuns)
	require.NotEmpty(t, chRuns.Columns)
	require.Equal(t, "id", chRuns.Columns[0].Name)
	require.Equal(t, "STRING", chRuns.Columns[0].Type)
}

// ListInsightsEventSchemas has no backing event-schema-catalog implementation
// in pkg/duckdb/insights and stays a 501 stub regardless of DuckDB availability.
func TestInsightsEventSchemasStillStubbed(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()
	service := NewService(ServiceOptions{DuckDB: db})

	t.Run("ListInsightsEventSchemas", func(t *testing.T) {
		_, err := service.ListInsightsEventSchemas(context.Background(), &apiv2.ListInsightsEventSchemasRequest{})
		require.Equal(t, codes.Unimplemented, status.Code(err))
		require.ErrorContains(t, err, "Insights not implemented in OSS")
	})
}

// TestQueryInsights_RecoversPanics pins that a panic anywhere in the
// insights pipeline becomes a 500 for this one request instead of
// propagating out of the handler (which, served over gRPC, would crash the
// process).
func TestQueryInsights_RecoversPanics(t *testing.T) {
	service := NewService(ServiceOptions{DuckDB: &sql.DB{}})
	req := &apiv2.QueryInsightsRequest{Query: "SELECT run_id FROM runs"}

	t.Run("transpile", func(t *testing.T) {
		orig := transpileInsights
		t.Cleanup(func() { transpileInsights = orig })
		transpileInsights = func(string, uuid.UUID, uuid.UUID) (*insights.TranspileResult, error) {
			panic("boom")
		}

		var (
			resp *apiv2.QueryInsightsResponse
			err  error
		)
		require.NotPanics(t, func() { resp, err = service.QueryInsights(context.Background(), req) })
		require.Nil(t, resp)
		require.Equal(t, codes.Internal, status.Code(err))
		require.ErrorContains(t, err, "Internal error running the Insights query")
	})

	t.Run("execute", func(t *testing.T) {
		orig := executeInsights
		t.Cleanup(func() { executeInsights = orig })
		executeInsights = func(context.Context, *sql.DB, *insights.TranspileResult) (*insights.Result, error) {
			var m map[string]int
			m["x"]++ //nolint:staticcheck // a real runtime panic, not just panic(...)
			return nil, nil
		}

		var (
			resp *apiv2.QueryInsightsResponse
			err  error
		)
		require.NotPanics(t, func() { resp, err = service.QueryInsights(context.Background(), req) })
		require.Nil(t, resp)
		require.Equal(t, codes.Internal, status.Code(err))
	})
}

func TestQueryInsights_InfoAndPathHints(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()
	service := NewService(ServiceOptions{DuckDB: db})

	resp, err := service.QueryInsights(context.Background(), &apiv2.QueryInsightsRequest{Query: "SELECT run_id, status FROM runs"})
	require.NoError(t, err)
	require.NotNil(t, resp.Data.Info)
	require.Equal(t, "runs", resp.Data.Info.GetPrimaryTable())
	require.Equal(t, []string{"runs"}, resp.Data.Info.Tables)
	require.True(t, resp.Data.Info.Limited)

	require.Len(t, resp.Data.Columns, 2)
	require.Len(t, resp.Data.Columns[0].PathHints, 1)
	require.Empty(t, resp.Data.Columns[0].PathHints[0].Path)
	require.Equal(t, apiv2.InsightsColumnHint_INSIGHTS_COLUMN_HINT_RUN_ID, resp.Data.Columns[0].PathHints[0].Hint)
	require.Empty(t, resp.Data.Columns[1].PathHints)

	resp, err = service.QueryInsights(context.Background(), &apiv2.QueryInsightsRequest{Query: "SHOW TABLES"})
	require.NoError(t, err)
	require.Len(t, resp.Data.Info.Tables, 6)
	require.False(t, resp.Data.Info.Limited)
}

// TestQueryInsights_ExecutionErrorNamesLogicalTables covers DuckDB error
// text about the rewritten SQL: its macro references must read as the
// logical table names. Quack transport, since jsonlines only surfaces an
// error's first line (which here doesn't quote the SQL at all).
func TestQueryInsights_ExecutionErrorNamesLogicalTables(t *testing.T) {
	binPath, err := exec.LookPath("duckdb")
	if err != nil {
		t.Skip("duckdb binary not found on PATH; skipping")
	}
	quackAddr := driver.EphemeralQuackAddr
	db, err := driver.Open(t.Context(), driver.Options{BinaryPath: binPath, DBFile: ":memory:", QuackAddr: &quackAddr})
	if err != nil {
		t.Skipf("opening quack duckdb: %v", err)
	}
	defer func() { _ = db.Close() }()
	require.NoError(t, duckdb.Migrate(t.Context(), db, duckdb.ModeMemory))
	service := NewService(ServiceOptions{DuckDB: db})

	resp, err := service.QueryInsights(context.Background(), &apiv2.QueryInsightsRequest{Query: "SELECT length(queued_at) FROM runs"})
	require.NoError(t, err)
	require.Len(t, resp.Data.Diagnostics, 1)
	msg := resp.Data.Diagnostics[0].Message
	require.Equal(t, "execution-error", resp.Data.Diagnostics[0].Code)
	require.Contains(t, msg, "length(TIMESTAMP WITH TIME ZONE)")
	require.NotContains(t, msg, "insights_runs")
	require.NotContains(t, msg, "LINE 1")
}

// TestQueryInsights_EncodesUnrepresentableNumbers covers cells JSON (and so
// structpb) can't carry as-is: non-finite floats and integers past 2^53.
// Uses a quack-transport connection (production's transport) since the
// jsonlines one already decodes BIGINT through a float64.
func TestQueryInsights_EncodesUnrepresentableNumbers(t *testing.T) {
	binPath, err := exec.LookPath("duckdb")
	if err != nil {
		t.Skip("duckdb binary not found on PATH; skipping")
	}
	quackAddr := driver.EphemeralQuackAddr
	db, err := driver.Open(t.Context(), driver.Options{BinaryPath: binPath, DBFile: ":memory:", QuackAddr: &quackAddr})
	if err != nil {
		t.Skipf("opening quack duckdb: %v", err)
	}
	defer func() { _ = db.Close() }()
	require.NoError(t, duckdb.Migrate(t.Context(), db, duckdb.ModeMemory))
	service := NewService(ServiceOptions{DuckDB: db})

	resp, err := service.QueryInsights(context.Background(), &apiv2.QueryInsightsRequest{
		Query: "SELECT 'inf'::DOUBLE AS a, '-inf'::DOUBLE AS b, 'nan'::DOUBLE AS c, 9007199254740993::BIGINT AS d, 42::BIGINT AS e",
	})
	require.NoError(t, err)
	require.Len(t, resp.Data.Rows, 1)
	v := resp.Data.Rows[0].Values
	require.Equal(t, "Infinity", v[0].GetStringValue())
	require.Equal(t, "-Infinity", v[1].GetStringValue())
	require.Equal(t, "NaN", v[2].GetStringValue())
	require.Equal(t, "9007199254740993", v[3].GetStringValue())
	require.Equal(t, float64(42), v[4].GetNumberValue())
}

func TestQueryInsights_ClickHouseRequiresReadOnlyDSN(t *testing.T) {
	service := NewService(ServiceOptions{
		ClickHouse: &chdriver.Handle{Mode: chdriver.ModeRemote, ReadOnly: nil},
	})

	resp, err := service.QueryInsights(context.Background(), &apiv2.QueryInsightsRequest{
		Query: "SELECT id FROM runs",
	})
	require.Nil(t, resp)
	require.Error(t, err)
	require.Equal(t, codes.Unimplemented, status.Code(err))
	require.Contains(t, err.Error(), "--clickhouse-readonly-dsn")
}
