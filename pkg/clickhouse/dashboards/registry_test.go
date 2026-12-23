package dashboards

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// mockColumnType implements driver.ColumnType for unit testing.
type mockColumnType struct {
	name     string
	dbType   string
	nullable bool
	scanType reflect.Type
}

func (m mockColumnType) Name() string             { return m.name }
func (m mockColumnType) Nullable() bool           { return m.nullable }
func (m mockColumnType) ScanType() reflect.Type   { return m.scanType }
func (m mockColumnType) DatabaseTypeName() string { return m.dbType }

// mockRows implements driver.Rows and mimics clickhouse-go/v2's strict typed
// Scan semantics when colTypes are supplied.
type mockRows struct {
	columns  []string
	colTypes []driver.ColumnType
	rows     [][]any
	idx      int
	scanErr  error
	iterErr  error
	closed   bool
}

func (r *mockRows) Next() bool {
	if r.closed || r.idx >= len(r.rows) {
		return false
	}
	r.idx++
	return true
}

func (r *mockRows) Scan(dest ...any) error {
	if r.scanErr != nil {
		return r.scanErr
	}
	if r.idx == 0 || r.idx > len(r.rows) {
		return fmt.Errorf("mockRows.Scan called out of bounds (idx=%d)", r.idx)
	}
	src := r.rows[r.idx-1]
	if len(dest) != len(src) {
		return fmt.Errorf("mockRows.Scan: expected %d dest args, got %d", len(src), len(dest))
	}
	for i, d := range dest {
		dv := reflect.ValueOf(d)
		if dv.Kind() != reflect.Pointer || dv.IsNil() {
			return fmt.Errorf("mockRows.Scan: dest[%d] must be non-nil pointer, got %T", i, d)
		}
		target := dv.Elem()

		// Enforce clickhouse-go/v2's typed-destination requirement when ColumnTypes is provided.
		if i < len(r.colTypes) && r.colTypes[i] != nil && r.colTypes[i].ScanType() != nil {
			wantType := r.colTypes[i].ScanType()
			if target.Type() != wantType {
				return fmt.Errorf("mockRows.Scan: column %q expects *%s, got %T", r.columns[i], wantType, d)
			}
		}

		val := src[i]
		if val == nil {
			// Assign zero value (nil for pointers/slices/interfaces).
			target.Set(reflect.Zero(target.Type()))
			continue
		}

		sv := reflect.ValueOf(val)
		if sv.Type().AssignableTo(target.Type()) {
			target.Set(sv)
			continue
		}
		// Handle Nullable columns whose ScanType is *T while the test provides T.
		if target.Kind() == reflect.Pointer && sv.Type().AssignableTo(target.Type().Elem()) {
			ptr := reflect.New(target.Type().Elem())
			ptr.Elem().Set(sv)
			target.Set(ptr)
			continue
		}
		return fmt.Errorf("mockRows.Scan: cannot assign %T to %s for column %q", val, target.Type(), r.columns[i])
	}
	return nil
}

func (r *mockRows) ScanStruct(any) error         { return errors.New("not implemented") }
func (r *mockRows) ColumnTypes() []driver.ColumnType { return r.colTypes }
func (r *mockRows) Totals(...any) error          { return errors.New("not implemented") }
func (r *mockRows) Columns() []string            { return r.columns }
func (r *mockRows) Close() error                 { r.closed = true; return nil }
func (r *mockRows) Err() error                   { return r.iterErr }
func (r *mockRows) HasData() bool                { return !r.closed && r.idx < len(r.rows) }

// mockConn embeds driver.Conn and captures queries for assertions.
type mockConn struct {
	driver.Conn
	queryFn   func(ctx context.Context, query string, args ...any) (driver.Rows, error)
	lastQuery string
	lastArgs  []any
	calls     int
}

func (m *mockConn) Query(ctx context.Context, query string, args ...any) (driver.Rows, error) {
	m.calls++
	m.lastQuery = query
	m.lastArgs = append([]any(nil), args...)
	if m.queryFn != nil {
		return m.queryFn(ctx, query, args...)
	}
	return &mockRows{}, nil
}

func TestGet_ValidationAndUnknownKey(t *testing.T) {
	now := time.Now().UTC()

	t.Run("missing accountID or envID", func(t *testing.T) {
		conn := &mockConn{}
		_, err := Get(context.Background(), conn, Scope{EnvID: uuid.New()}, KeySessionKeys)
		require.Error(t, err)
		require.Contains(t, err.Error(), "accountID and envID are required")
		require.Equal(t, 0, conn.calls)

		_, err = Get(context.Background(), conn, Scope{AccountID: uuid.New()}, KeySessionKeys)
		require.Error(t, err)
		require.Equal(t, 0, conn.calls)
	})

	t.Run("inverted time range returns InvalidArgumentError", func(t *testing.T) {
		conn := &mockConn{}
		_, err := Get(context.Background(), conn, Scope{
			AccountID: uuid.New(),
			EnvID:     uuid.New(),
			From:      now,
			To:        now.Add(-time.Minute),
		}, KeySessions)
		var iae *InvalidArgumentError
		require.ErrorAs(t, err, &iae)
		require.Equal(t, 0, conn.calls)
	})

	t.Run("unrecognized key returns nil, nil", func(t *testing.T) {
		conn := &mockConn{}
		res, err := Get(context.Background(), conn, Scope{
			AccountID: uuid.New(),
			EnvID:     uuid.New(),
		}, "does_not_exist")
		require.NoError(t, err)
		require.Nil(t, res)
		require.Equal(t, 0, conn.calls)
	})

	t.Run("nil connection returns error", func(t *testing.T) {
		_, err := Get(context.Background(), nil, Scope{
			AccountID: uuid.New(),
			EnvID:     uuid.New(),
		}, KeySessionKeys)
		require.Error(t, err)
		require.Contains(t, err.Error(), "connection is nil")
	})
}

func TestGet_TimeoutOnlyReportsItsOwnDeadline(t *testing.T) {
	scope := Scope{AccountID: uuid.New(), EnvID: uuid.New()}

	conn := &mockConn{
		queryFn: func(ctx context.Context, _ string, _ ...any) (driver.Rows, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}

	// Caller cancellation must NOT report Get's time limit.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := Get(ctx, conn, scope, KeySessionKeys)
	require.ErrorIs(t, err, context.Canceled)
	require.NotContains(t, err.Error(), "time limit")

	// Get's own timeout MUST report its time limit.
	SetGetTimeout(t, time.Millisecond)
	_, err = Get(context.Background(), conn, scope, KeySessionKeys)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorContains(t, err, "time limit")
}

func TestGet_ScansTypedAndNullableColumns(t *testing.T) {
	ts := time.Date(2026, 5, 1, 12, 0, 0, 123000000, time.UTC)
	nonNilTS := ts.Add(time.Second)

	rows := &mockRows{
		columns: []string{"k", "created_at", "opt_ts", "opt_nil"},
		colTypes: []driver.ColumnType{
			mockColumnType{name: "k", dbType: "String", scanType: reflect.TypeOf("")},
			mockColumnType{name: "created_at", dbType: "DateTime64(3)", scanType: reflect.TypeOf(time.Time{})},
			mockColumnType{name: "opt_ts", dbType: "Nullable(DateTime64(3))", nullable: true, scanType: reflect.TypeOf((*time.Time)(nil))},
			mockColumnType{name: "opt_nil", dbType: "Nullable(DateTime64(3))", nullable: true, scanType: reflect.TypeOf((*time.Time)(nil))},
		},
		rows: [][]any{
			{"user", ts, nonNilTS, nil},
		},
	}
	conn := &mockConn{
		queryFn: func(context.Context, string, ...any) (driver.Rows, error) {
			return rows, nil
		},
	}

	res, err := Get(context.Background(), conn, Scope{AccountID: uuid.New(), EnvID: uuid.New()}, KeySessionKeys)
	require.NoError(t, err)
	require.True(t, rows.closed)
	require.Equal(t, []string{"k", "created_at", "opt_ts", "opt_nil"}, res.Columns)
	require.Len(t, res.Rows, 1)
	require.Equal(t, "user", res.Rows[0][0])
	require.Equal(t, ts, res.Rows[0][1])
	require.Equal(t, nonNilTS, res.Rows[0][2])
	require.Nil(t, res.Rows[0][3])
}

func TestGet_PropagatesRowsErrAndScanErr(t *testing.T) {
	scope := Scope{AccountID: uuid.New(), EnvID: uuid.New()}

	t.Run("scan error", func(t *testing.T) {
		rows := &mockRows{
			columns: []string{"key"},
			rows:    [][]any{{"k"}},
			scanErr: errors.New("boom scan"),
		}
		conn := &mockConn{
			queryFn: func(context.Context, string, ...any) (driver.Rows, error) {
				return rows, nil
			},
		}
		_, err := Get(context.Background(), conn, scope, KeySessionKeys)
		require.ErrorContains(t, err, "scanning row")
		require.ErrorContains(t, err, "boom scan")
		require.True(t, rows.closed)
	})

	t.Run("rows.Err", func(t *testing.T) {
		rows := &mockRows{
			columns: []string{"key"},
			iterErr: errors.New("stream reset"),
		}
		conn := &mockConn{
			queryFn: func(context.Context, string, ...any) (driver.Rows, error) {
				return rows, nil
			},
		}
		_, err := Get(context.Background(), conn, scope, KeySessionKeys)
		require.ErrorContains(t, err, "reading rows")
		require.ErrorContains(t, err, "stream reset")
		require.True(t, rows.closed)
	})
}

func TestResolveLimit(t *testing.T) {
	require.Equal(t, defaultLimit, resolveLimit(0))
	require.Equal(t, defaultLimit, resolveLimit(-5))
	require.Equal(t, 1, resolveLimit(1))
	require.Equal(t, 50, resolveLimit(50))
	require.Equal(t, maxLimit, resolveLimit(100))
	require.Equal(t, maxLimit, resolveLimit(500))
}
