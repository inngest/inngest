package insights

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/chcol"
	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type mockColumnType struct {
	name     string
	dbType   string
	scanType reflect.Type
	nullable bool
}

func (m mockColumnType) Name() string             { return m.name }
func (m mockColumnType) Nullable() bool           { return m.nullable }
func (m mockColumnType) ScanType() reflect.Type   { return m.scanType }
func (m mockColumnType) DatabaseTypeName() string { return m.dbType }

type mockRows struct {
	cols   []chdriver.ColumnType
	rows   [][]any
	idx    int
	err    error
	closed bool
}

func (r *mockRows) Next() bool {
	if r.idx >= len(r.rows) {
		return false
	}
	r.idx++
	return true
}

func (r *mockRows) Scan(dest ...any) error {
	row := r.rows[r.idx-1]
	for i, d := range dest {
		val := row[i]
		if val == nil {
			continue
		}
		dv := reflect.ValueOf(d)
		if dv.Kind() != reflect.Pointer {
			return errors.New("dest must be pointer")
		}
		sv := reflect.ValueOf(val)
		if sv.Type().AssignableTo(dv.Elem().Type()) {
			dv.Elem().Set(sv)
		} else if dv.Elem().Kind() == reflect.Pointer && sv.Type().AssignableTo(dv.Elem().Type().Elem()) {
			ptr := reflect.New(sv.Type())
			ptr.Elem().Set(sv)
			dv.Elem().Set(ptr)
		} else {
			return errors.New("mock scan type mismatch")
		}
	}
	return nil
}

func (r *mockRows) ScanStruct(any) error               { return nil }
func (r *mockRows) ColumnTypes() []chdriver.ColumnType { return r.cols }
func (r *mockRows) Totals(...any) error                { return nil }
func (r *mockRows) Columns() []string {
	out := make([]string, len(r.cols))
	for i, c := range r.cols {
		out[i] = c.Name()
	}
	return out
}
func (r *mockRows) Close() error { r.closed = true; return nil }
func (r *mockRows) Err() error   { return r.err }
func (r *mockRows) HasData() bool {
	return len(r.rows) > 0
}

type mockConn struct {
	chdriver.Conn
	queryFn func(ctx context.Context, query string, args ...any) (chdriver.Rows, error)
}

func (c *mockConn) Query(ctx context.Context, query string, args ...any) (chdriver.Rows, error) {
	return c.queryFn(ctx, query, args...)
}

func TestExecuteScansAllClickHouseTypesAndPathHints(t *testing.T) {
	tr, err := Transpile("SELECT * FROM runs", testAccountID, testEnvID, WithNow(testNow))
	require.NoError(t, err)

	appUUID := uuid.MustParse("22222222-2222-2222-2222-222222222222")
	ts := time.Date(2026, 6, 15, 11, 30, 0, 0, time.UTC)
	jObj := chcol.NewJSON()
	jObj.SetValueAtPath("name", "app/order.created")
	dynVal := chcol.NewDynamic(map[string]any{"ok": true})
	var nilStr *string

	rows := &mockRows{
		cols: []chdriver.ColumnType{
			mockColumnType{name: "id", dbType: "String", scanType: reflect.TypeOf("")},
			mockColumnType{name: "app_id", dbType: "UUID", scanType: reflect.TypeOf(uuid.UUID{})},
			mockColumnType{name: "queued_at", dbType: "DateTime64(3)", scanType: reflect.TypeOf(time.Time{})},
			mockColumnType{name: "is_deferred", dbType: "Bool", scanType: reflect.TypeOf(false)},
			mockColumnType{name: "inputs", dbType: "Array(JSON(max_dynamic_paths = 64))", scanType: reflect.TypeOf([]*chcol.JSON{})},
			mockColumnType{name: "output", dbType: "Dynamic", scanType: reflect.TypeOf(chcol.Dynamic{})},
			mockColumnType{name: "attributes", dbType: "Map(String, String)", scanType: reflect.TypeOf(map[string]string{})},
			mockColumnType{name: "trace_id", dbType: "Nullable(String)", scanType: reflect.TypeOf((*string)(nil)), nullable: true},
		},
		rows: [][]any{
			{
				"01JRUN00000000000000000001",
				appUUID,
				ts,
				true,
				[]*chcol.JSON{jObj},
				dynVal,
				map[string]string{"_inngest.app.name": "billing"},
				nilStr,
			},
		},
	}

	var gotSQL string
	conn := &mockConn{
		queryFn: func(ctx context.Context, query string, args ...any) (chdriver.Rows, error) {
			gotSQL = query
			return rows, nil
		},
	}

	res, err := Execute(context.Background(), conn, nil, tr)
	require.NoError(t, err)
	require.True(t, rows.closed)
	require.Equal(t, tr.SQL, gotSQL)

	require.Len(t, res.Columns, 8)
	require.Equal(t, ColumnTypeString, res.Columns[0].Type)
	require.Equal(t, HintRunID, res.Columns[0].Hint())
	require.Equal(t, ColumnTypeString, res.Columns[1].Type)
	require.Equal(t, HintAppID, res.Columns[1].Hint())
	require.Equal(t, ColumnTypeDatetime, res.Columns[2].Type)
	require.Equal(t, ColumnTypeBoolean, res.Columns[3].Type)
	require.Equal(t, ColumnTypeJSON, res.Columns[4].Type)
	require.Equal(t, ColumnTypeJSON, res.Columns[5].Type)
	require.Equal(t, ColumnTypeJSON, res.Columns[6].Type)
	require.Equal(t, ColumnTypeString, res.Columns[7].Type)

	require.Len(t, res.Rows, 1)
	row := res.Rows[0]
	require.Equal(t, "01JRUN00000000000000000001", row[0])
	require.Equal(t, appUUID.String(), row[1])
	require.Equal(t, ts, row[2])
	require.Equal(t, true, row[3])
	require.Equal(t, []any{map[string]any{"name": "app/order.created"}}, row[4])
	require.Equal(t, map[string]any{"ok": true}, row[5])
	require.Equal(t, map[string]any{"_inngest.app.name": "billing"}, row[6])
	require.Nil(t, row[7])
}

func TestExecuteTimeoutInvokesCancelFn(t *testing.T) {
	origTimeout := executeTimeout
	executeTimeout = 50 * time.Millisecond
	t.Cleanup(func() { executeTimeout = origTimeout })

	tr, err := Transpile("SELECT id FROM runs", testAccountID, testEnvID)
	require.NoError(t, err)

	var cancelledID atomic.Value
	cancelCalled := make(chan struct{}, 1)

	conn := &mockConn{
		queryFn: func(ctx context.Context, query string, args ...any) (chdriver.Rows, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}

	cancelFn := func(ctx context.Context, queryID string) error {
		// Detached cancel context must NOT already be cancelled.
		require.NoError(t, ctx.Err())
		cancelledID.Store(queryID)
		select {
		case cancelCalled <- struct{}{}:
		default:
		}
		return nil
	}

	_, err = Execute(context.Background(), conn, cancelFn, tr)
	require.Error(t, err)
	var eerr *ExecutionError
	require.True(t, errors.As(err, &eerr))
	require.Contains(t, eerr.Error(), "time limit")

	select {
	case <-cancelCalled:
		qid, ok := cancelledID.Load().(string)
		require.True(t, ok)
		require.True(t, len(qid) > len("insights-"))
	case <-time.After(time.Second):
		t.Fatal("expected cancelFn to be called on timeout")
	}
}

func TestExecuteResultBytesLimitInvokesCancelFn(t *testing.T) {
	origMaxBytes := maxResultBytes
	maxResultBytes = 64
	t.Cleanup(func() { maxResultBytes = origMaxBytes })

	tr, err := Transpile("SELECT id FROM runs", testAccountID, testEnvID)
	require.NoError(t, err)

	rows := &mockRows{
		cols: []chdriver.ColumnType{
			mockColumnType{name: "id", dbType: "String", scanType: reflect.TypeOf("")},
		},
		rows: [][]any{
			{"0123456789012345678901234567890123456789012345678901234567890123456789"},
		},
	}

	conn := &mockConn{
		queryFn: func(ctx context.Context, query string, args ...any) (chdriver.Rows, error) {
			return rows, nil
		},
	}

	var called atomic.Bool
	cancelFn := func(ctx context.Context, queryID string) error {
		called.Store(true)
		return nil
	}

	_, err = Execute(context.Background(), conn, cancelFn, tr)
	require.Error(t, err)
	var eerr *ExecutionError
	require.True(t, errors.As(err, &eerr))
	require.True(t, errors.Is(err, errResultTooLarge))
	require.True(t, called.Load())
}

func TestExecuteNilTranspileResultDoesNotPanic(t *testing.T) {
	// Both conn == nil and non-nil conn must return an *ExecutionError without panicking when tr == nil.
	t.Run("nil conn and nil tr", func(t *testing.T) {
		_, err := Execute(context.Background(), nil, nil, nil)
		require.Error(t, err)
		var eerr *ExecutionError
		require.True(t, errors.As(err, &eerr))
		require.Contains(t, eerr.Error(), "transpile result is nil")
	})

	t.Run("non-nil conn and nil tr", func(t *testing.T) {
		conn := &mockConn{}
		_, err := Execute(context.Background(), conn, nil, nil)
		require.Error(t, err)
		var eerr *ExecutionError
		require.True(t, errors.As(err, &eerr))
		require.Contains(t, eerr.Error(), "transpile result is nil")
	})

	t.Run("nil conn and non-nil tr", func(t *testing.T) {
		tr, err := Transpile("SELECT id FROM runs", testAccountID, testEnvID)
		require.NoError(t, err)
		_, err = Execute(context.Background(), nil, nil, tr)
		require.Error(t, err)
		var eerr *ExecutionError
		require.True(t, errors.As(err, &eerr))
		require.Contains(t, eerr.Error(), "connection is nil")
		require.Equal(t, tr.Start, eerr.Start)
		require.Equal(t, tr.End, eerr.End)
	})
}

func TestExecuteCancelErrorDoesNotPanic(t *testing.T) {
	origTimeout := executeTimeout
	executeTimeout = 30 * time.Millisecond
	t.Cleanup(func() { executeTimeout = origTimeout })

	tr, err := Transpile("SELECT id FROM runs", testAccountID, testEnvID)
	require.NoError(t, err)

	conn := &mockConn{
		queryFn: func(ctx context.Context, query string, args ...any) (chdriver.Rows, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}

	var called atomic.Bool
	cancelFn := func(ctx context.Context, queryID string) error {
		called.Store(true)
		return errors.New("simulated cancel failure")
	}

	_, err = Execute(context.Background(), conn, cancelFn, tr)
	require.Error(t, err)
	require.True(t, called.Load())
}

func TestExecuteDecodesJSONColumns(t *testing.T) {
	t.Run("runs wildcard decodes inputs, attributes, output, error", func(t *testing.T) {
		tr, err := Transpile("SELECT * FROM runs", testAccountID, testEnvID)
		require.NoError(t, err)

		rows := &mockRows{
			cols: []chdriver.ColumnType{
				mockColumnType{name: "inputs", dbType: "Array(String)", scanType: reflect.TypeOf([]string{})},
				mockColumnType{name: "output", dbType: "Nullable(String)", scanType: reflect.TypeOf((*string)(nil))},
				mockColumnType{name: "error", dbType: "Nullable(String)", scanType: reflect.TypeOf((*string)(nil))},
				mockColumnType{name: "attributes", dbType: "Map(String, String)", scanType: reflect.TypeOf(map[string]string{})},
			},
			rows: [][]any{
				{
					[]string{
						`{"id":"01EVT1","name":"demo/run","data":{"count":42},"meta":{"sessions":{"conversation_id":"c1"}}}`,
					},
					new(`{"ok":true,"n":7}`),
					new(`"boom"`),
					map[string]string{
						"_inngest.app.name":       "ts-express",
						"_inngest.started_at":     "1797357063316",
						"_inngest.event.ids":      `["01EVT1","01EVT2"]`,
						"_inngest.event.sessions": `[{"key":"conversation_id","id":"c1"}]`,
					},
				},
				{
					[]string{`not-json`},
					new(`null`),
					(*string)(nil),
					map[string]string{
						"_inngest.event.ids": `[bad`,
					},
				},
			},
		}

		conn := &mockConn{
			queryFn: func(ctx context.Context, query string, args ...any) (chdriver.Rows, error) {
				return rows, nil
			},
		}

		res, err := Execute(context.Background(), conn, nil, tr)
		require.NoError(t, err)
		require.Len(t, res.Rows, 2)

		// Row 0: inputs decoded into objects, output into map, error into unquoted string,
		// attributes decoded for array/object JSON values while keeping strings & numeric strings intact.
		require.Equal(t, []any{
			map[string]any{
				"id":   "01EVT1",
				"name": "demo/run",
				"data": map[string]any{"count": int64(42)},
				"meta": map[string]any{"sessions": map[string]any{"conversation_id": "c1"}},
			},
		}, res.Rows[0][0])
		require.Equal(t, map[string]any{"ok": true, "n": int64(7)}, res.Rows[0][1])
		require.Equal(t, "boom", res.Rows[0][2])
		require.Equal(t, map[string]any{
			"_inngest.app.name":       "ts-express",
			"_inngest.started_at":     "1797357063316",
			"_inngest.event.ids":      []any{"01EVT1", "01EVT2"},
			"_inngest.event.sessions": []any{map[string]any{"key": "conversation_id", "id": "c1"}},
		}, res.Rows[0][3])

		// Row 1: invalid JSON falls back verbatim, JSON null decodes to nil, SQL NULL stays nil.
		require.Equal(t, []any{"not-json"}, res.Rows[1][0])
		require.Nil(t, res.Rows[1][1])
		require.Nil(t, res.Rows[1][2])
		require.Equal(t, map[string]any{"_inngest.event.ids": "[bad"}, res.Rows[1][3])

		// Column types preserved as JSON.
		require.Equal(t, ColumnTypeJSON, res.Columns[0].Type)
		require.Equal(t, ColumnTypeJSON, res.Columns[1].Type)
		require.Equal(t, ColumnTypeJSON, res.Columns[2].Type)
		require.Equal(t, ColumnTypeJSON, res.Columns[3].Type)
	})

	t.Run("explicit projections, ARRAY JOIN inputs, and subscripted attributes decode", func(t *testing.T) {
		tr, err := Transpile(`
			SELECT inp, inputs[1] AS first_in, attributes['_inngest.event.ids'] AS ev_ids, attributes['_inngest.app.name'] AS app
			FROM runs
			ARRAY JOIN inputs AS inp
		`, testAccountID, testEnvID)
		require.NoError(t, err)

		rows := &mockRows{
			cols: []chdriver.ColumnType{
				mockColumnType{name: "inp", dbType: "String", scanType: reflect.TypeOf("")},
				mockColumnType{name: "first_in", dbType: "String", scanType: reflect.TypeOf("")},
				mockColumnType{name: "ev_ids", dbType: "String", scanType: reflect.TypeOf("")},
				mockColumnType{name: "app", dbType: "String", scanType: reflect.TypeOf("")},
			},
			rows: [][]any{
				{
					`{"id":"01EVT1"}`,
					`{"id":"01EVT1"}`,
					`["01EVT1"]`,
					`ts-express`,
				},
			},
		}

		conn := &mockConn{
			queryFn: func(ctx context.Context, query string, args ...any) (chdriver.Rows, error) {
				return rows, nil
			},
		}

		res, err := Execute(context.Background(), conn, nil, tr)
		require.NoError(t, err)
		require.Equal(t, map[string]any{"id": "01EVT1"}, res.Rows[0][0])
		require.Equal(t, map[string]any{"id": "01EVT1"}, res.Rows[0][1])
		require.Equal(t, []any{"01EVT1"}, res.Rows[0][2])
		require.Equal(t, "ts-express", res.Rows[0][3])
		require.Equal(t, ColumnTypeJSON, res.Columns[0].Type)
		require.Equal(t, ColumnTypeJSON, res.Columns[1].Type)
	})
}

func TestDecodeJSONStringPreservesLargeIntegerPrecision(t *testing.T) {
	raw := `{"i64":9223372036854775807,"u64_min":9223372036854775808,"u64_max":18446744073709551615,"neg_big":-9223372036854775809,"pos_big":18446744073709551616,"flt":1.5,"sci":1e20}`
	got, ok := decodeJSONString(raw)
	require.True(t, ok)

	m, ok := got.(map[string]any)
	require.True(t, ok)
	require.Equal(t, int64(9223372036854775807), m["i64"])
	require.Equal(t, uint64(9223372036854775808), m["u64_min"])
	require.Equal(t, uint64(18446744073709551615), m["u64_max"])
	require.Equal(t, "-9223372036854775809", m["neg_big"])
	require.Equal(t, "18446744073709551616", m["pos_big"])
	require.Equal(t, float64(1.5), m["flt"])
	require.Equal(t, float64(1e20), m["sci"])
}

func TestNormalizeScannedValueIP(t *testing.T) {
	require.Equal(t, "192.0.2.1", normalizeScannedValue(net.ParseIP("192.0.2.1")))
	require.Equal(t, "2001:db8::1", normalizeScannedValue(net.ParseIP("2001:db8::1")))
	require.Equal(t, "", normalizeScannedValue(net.IP(nil)))
	require.Equal(t, "198.51.100.7", normalizeScannedValue(netip.MustParseAddr("198.51.100.7")))
	require.Equal(t, "", normalizeScannedValue(netip.Addr{}))
}

func TestNormalizeScannedValueArrayUInt8SerializesAsJSONArray(t *testing.T) {
	flat := normalizeScannedValueWithType([]uint8{1, 2, 255}, "Array(UInt8)")
	b, err := json.Marshal(JSONSafeValue(flat))
	require.NoError(t, err)
	require.Equal(t, `[1,2,255]`, string(b))

	nested := normalizeScannedValueWithType([][]uint8{{1, 2}, {3}}, "Array(Array(UInt8))")
	b, err = json.Marshal(JSONSafeValue(nested))
	require.NoError(t, err)
	require.Equal(t, `[[1,2],[3]]`, string(b))

	mapped := normalizeScannedValueWithType(map[string][]uint8{"k": {4, 5}}, "Map(String, Array(UInt8))")
	b, err = json.Marshal(JSONSafeValue(mapped))
	require.NoError(t, err)
	require.Equal(t, `{"k":[4,5]}`, string(b))

	// End-to-end Execute check with mock ClickHouse rows returning Array(UInt8)
	// and Array(Array(UInt8)).
	tr, err := Transpile("SELECT id FROM runs", testAccountID, testEnvID)
	require.NoError(t, err)
	conn := &mockConn{
		queryFn: func(ctx context.Context, query string, args ...any) (chdriver.Rows, error) {
			return &mockRows{
				cols: []chdriver.ColumnType{
					mockColumnType{name: "a", dbType: "Array(UInt8)", scanType: reflect.TypeOf([]uint8(nil))},
					mockColumnType{name: "b", dbType: "Array(Array(UInt8))", scanType: reflect.TypeOf([][]uint8(nil))},
				},
				rows: [][]any{
					{[]uint8{1, 2}, [][]uint8{{3, 4}}},
				},
			}, nil
		},
	}
	res, err := Execute(context.Background(), conn, nil, tr)
	require.NoError(t, err)
	require.Len(t, res.Rows, 1)
	rowJSON, err := json.Marshal(JSONSafeRows(res.Rows)[0])
	require.NoError(t, err)
	require.Equal(t, `[[1,2],[[3,4]]]`, string(rowJSON))
}
