package insights

import (
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2/lib/chcol"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestTryShortCircuitShowTablesAndDescribe(t *testing.T) {
	t.Run("SHOW TABLES", func(t *testing.T) {
		for _, q := range []string{"SHOW TABLES", "  show tables ; ", "-- comment\nSHOW TABLES;"} {
			sc, ok, err := TryShortCircuit(q)
			require.True(t, ok, "query: %s", q)
			require.NoError(t, err)
			require.Equal(t, []string{
				"events",
				"extended_trace_spans",
				"metadata",
				"runs",
				"step_attempts",
				"steps",
			}, sc.Tables)
			require.Len(t, sc.Result.Columns, 2)
			require.Len(t, sc.Result.Rows, 6)
		}
	})

	t.Run("DESCRIBE each logical table", func(t *testing.T) {
		expectedCols := map[string][]string{
			"runs": {
				"id", "app_id", "function_id", "queued_at", "scheduled_at", "started_at", "ended_at",
				"triggering_event_name", "app_name", "function_slug", "status", "inputs", "output",
				"error", "attributes", "event_ids", "is_deferred", "defer_parent_fn_slug",
				"defer_parent_run_ids", "trace_id", "sessions.key", "sessions.id",
			},
			"steps": {
				"run_id", "run_queued_at", "app_id", "function_id", "queued_at", "started_at", "ended_at",
				"name", "type", "id", "loop_index", "attempt", "status", "output", "error", "attributes",
			},
			"step_attempts": {
				"run_id", "run_queued_at", "app_id", "function_id", "queued_at", "started_at", "ended_at",
				"name", "type", "id", "loop_index", "attempt", "status", "output", "error", "attributes",
			},
			"extended_trace_spans": {
				"run_id", "run_queued_at", "app_id", "function_id", "step_id", "step_index", "step_attempt",
				"trace_id", "span_id", "parent_span_id", "start_time", "end_time", "name", "kind",
				"scope_name", "scope_version", "service_name", "attributes",
			},
			"metadata": {
				"run_id", "run_queued_at", "updated_at", "app_id", "function_id", "app_name", "function_slug",
				"step_id", "step_index", "step_attempt", "span_id", "level", "step_type",
				"inngest_keys", "inngest", "metadata",
			},
			"events": {
				"id", "name", "data", "v", "ts", "ts_dt", "received_at", "received_at_dt",
			},
		}

		for tbl, wantCols := range expectedCols {
			for _, q := range []string{
				"DESCRIBE " + tbl,
				"DESCRIBE TABLE " + tbl + ";",
				"DESC `" + tbl + "`",
			} {
				sc, ok, err := TryShortCircuit(q)
				require.True(t, ok, "query: %s", q)
				require.NoError(t, err)
				require.Equal(t, []string{tbl}, sc.Tables)
				gotCols := make([]string, len(sc.Result.Rows))
				for i, row := range sc.Result.Rows {
					gotCols[i] = row[0].(string)
				}
				require.Equal(t, wantCols, gotCols, "table %s columns mismatch", tbl)
			}
		}
	})

	t.Run("DESCRIBE unknown table returns ValidationError", func(t *testing.T) {
		sc, ok, err := TryShortCircuit("DESCRIBE system_tables")
		require.True(t, ok)
		require.Nil(t, sc)
		var verr *ValidationError
		require.True(t, errors.As(err, &verr))
		require.Contains(t, verr.Message, "unknown table")
	})

	t.Run("normal SELECT does not short-circuit", func(t *testing.T) {
		sc, ok, err := TryShortCircuit("SELECT * FROM runs")
		require.False(t, ok)
		require.Nil(t, sc)
		require.NoError(t, err)
	})
}

func TestStaticSchemaAndLookup(t *testing.T) {
	all := AllTableSchemas()
	require.Len(t, all, 6)

	tbl, ok := LookupTableSchema("RUNS")
	require.True(t, ok)
	require.Equal(t, "runs", tbl.Name)
	require.Equal(t, HintRunID, tbl.Columns[0].Hint)

	_, ok = LookupTableSchema("runs_v3")
	require.False(t, ok)

	dump := StaticSchema()
	require.Len(t, dump.Tables, 6)
	require.NotEmpty(t, dump.Functions)

	b, err := json.Marshal(dump)
	require.NoError(t, err)
	require.NotContains(t, string(b), "_v3")

	for _, fn := range dump.Functions {
		require.NotEmpty(t, fn.Name)
		require.NotEmpty(t, fn.Description)
		require.NotEmpty(t, fn.DocsURL)
		require.NotEmpty(t, fn.Signature)
		require.True(t, IsAllowedFunction(fn.Name), "documented function %q must be allowed", fn.Name)
	}
}

func TestClickHouseToColumnType(t *testing.T) {
	cases := []struct {
		chType string
		want   ColumnType
	}{
		{"String", ColumnTypeString},
		{"LowCardinality(String)", ColumnTypeString},
		{"Nullable(String)", ColumnTypeString},
		{"LowCardinality(Nullable(String))", ColumnTypeString},
		{"FixedString(26)", ColumnTypeString},
		{"UUID", ColumnTypeString},
		{"Enum8('a' = 1, 'b' = 2)", ColumnTypeString},
		{"IPv4", ColumnTypeString},
		{"IPv6", ColumnTypeString},

		{"Bool", ColumnTypeBoolean},
		{"Nullable(Bool)", ColumnTypeBoolean},

		{"Int8", ColumnTypeNumber},
		{"Int32", ColumnTypeNumber},
		{"Int64", ColumnTypeNumber},
		{"Int128", ColumnTypeNumber},
		{"UInt8", ColumnTypeNumber},
		{"UInt16", ColumnTypeNumber},
		{"UInt64", ColumnTypeNumber},
		{"UInt256", ColumnTypeNumber},
		{"Float32", ColumnTypeNumber},
		{"Float64", ColumnTypeNumber},
		{"Decimal(18, 4)", ColumnTypeNumber},
		{"Decimal64(3)", ColumnTypeNumber},
		{"Nullable(Float64)", ColumnTypeNumber},
		{"SimpleAggregateFunction(max, UInt64)", ColumnTypeNumber},

		{"Date", ColumnTypeDatetime},
		{"Date32", ColumnTypeDatetime},
		{"DateTime", ColumnTypeDatetime},
		{"DateTime('UTC')", ColumnTypeDatetime},
		{"DateTime64(3)", ColumnTypeDatetime},
		{"DateTime64(3, 'UTC')", ColumnTypeDatetime},
		{"Nullable(DateTime64(3))", ColumnTypeDatetime},
		{"SimpleAggregateFunction(max, DateTime64(3))", ColumnTypeDatetime},
		{"IntervalSecond", ColumnTypeDatetime},

		{"JSON", ColumnTypeJSON},
		{"JSON(max_dynamic_paths = 64)", ColumnTypeJSON},
		{"Dynamic", ColumnTypeJSON},
		{"Variant(String, Int64)", ColumnTypeJSON},
		{"Array(String)", ColumnTypeJSON},
		{"Array(JSON(max_dynamic_paths = 64))", ColumnTypeJSON},
		{"Map(String, String)", ColumnTypeJSON},
		{"Map(String, Tuple(updated_at DateTime64(3), values Map(String, Dynamic)))", ColumnTypeJSON},
		{"Tuple(String, Int64)", ColumnTypeJSON},
		{"Nested(key String, id String)", ColumnTypeJSON},

		{"", ColumnTypeUnknown},
		{"Nothing", ColumnTypeUnknown},
		{"SomeFutureType", ColumnTypeUnknown},
	}

	for _, tc := range cases {
		t.Run(tc.chType, func(t *testing.T) {
			require.Equal(t, tc.want, ClickHouseToColumnType(tc.chType))
		})
	}
}

func TestUserFacingExecutionMessage(t *testing.T) {
	msg := "code: 47, message: Unknown expression or function identifier `foo` in scope SELECT foo FROM inngest.insights_step_attempts(account_id='abc', env_id='def') AS step_attempts (version 25.3.1.1 (official build))"
	got := UserFacingExecutionMessage(msg)
	require.Contains(t, got, "FROM step_attempts AS step_attempts")
	require.NotContains(t, got, "insights_step_attempts")
	require.NotContains(t, got, "account_id")
	require.NotContains(t, got, "official build")

	nested := "code: 47, message: Unknown expression identifier `kind`. In scope SELECT run_id, kind FROM insights_metadata(account_id = _CAST('00000000-0000-0000-0000-000000000001', 'UUID'), history_upper_bound = _CAST(1796963603874, 'Int64')) AS metadata LIMIT 1000"
	gotNested := UserFacingExecutionMessage(nested)
	require.Equal(t, "code: 47, message: Unknown expression identifier `kind`. In scope SELECT run_id, kind FROM metadata AS metadata LIMIT 1000", gotNested)
}

func TestJSONSafeValue(t *testing.T) {
	u := uuid.MustParse("11111111-2222-3333-4444-555555555555")
	require.Equal(t, "NaN", JSONSafeValue(math.NaN()))
	require.Equal(t, "Infinity", JSONSafeValue(math.Inf(1)))
	require.Equal(t, "-Infinity", JSONSafeValue(math.Inf(-1)))
	require.Equal(t, int64(42), JSONSafeValue(int64(42)))
	require.Equal(t, "9007199254740993", JSONSafeValue(int64(1<<53+1)))
	require.Equal(t, "18446744073709551615", JSONSafeValue(uint64(math.MaxUint64)))
	require.Equal(t, u.String(), JSONSafeValue(u))
	require.Equal(t, "99999999999999999999999999", JSONSafeValue(func() *big.Int {
		v, _ := new(big.Int).SetString("99999999999999999999999999", 10)
		return v
	}()))
	require.Equal(t, "hello", JSONSafeValue(chcol.NewVariant("hello")))
	require.Nil(t, JSONSafeValue(chcol.Variant{}))

	j := chcol.NewJSON()
	j.SetValueAtPath("a", int64(1<<53+5))
	require.Equal(t, map[string]any{"a": "9007199254740997"}, JSONSafeValue(j))
}

func TestIsAllowedFunction(t *testing.T) {
	allowed := []string{
		"count", "COUNT", "countIf", "sumIf", "avgOrNull", "groupArrayIf",
		"uniqExact", "uniqExactIf", "quantile", "quantiles", "argMax", "argMin",
		"JSONExtractString", "JSONExtractFloat", "JSONExtractBool", "JSONHas", "JSONType", "toJSONString",
		"arrayJoin", "arrayMap", "arrayFilter", "arrayExists", "has",
		"mapKeys", "mapValues", "mapContains",
		"toStartOfHour", "dateDiff", "now", "today", "fromUnixTimestamp64Milli",
		"CAST", "cast", "coalesce", "COALESCE", "if", "multiIf", "nullIf",
		"row_number", "rank", "dense_rank", "lag", "lead",
	}
	for _, fn := range allowed {
		require.True(t, IsAllowedFunction(fn), "expected %q to be allowed", fn)
	}

	blocked := []string{
		"", "file", "url", "s3", "remote", "remoteSecure", "cluster", "clusterAllReplicas",
		"odbc", "jdbc", "executable", "mysql", "postgresql", "format", "input",
		"numbers", "numbers_mt", "zeros", "generateRandom", "dictionary", "dictGet",
		"getSetting", "currentUser", "currentDatabase", "hostName", "version", "uptime",
		"sleep", "sleepEachRow", "throwIf", "view", "merge", "countIfIf",
	}
	for _, fn := range blocked {
		require.False(t, IsAllowedFunction(fn), "expected %q to be blocked", fn)
	}
}
