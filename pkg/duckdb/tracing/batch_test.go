package tracing

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	duckdbdriver "github.com/inngest/inngest/pkg/duckdb/driver"
	tracingv3 "github.com/inngest/inngest/pkg/tracing/v3"
	v3listener "github.com/inngest/inngest/pkg/tracing/v3/listener"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

var (
	batchTestAccountID  = uuid.New()
	batchTestEnvID      = uuid.New()
	batchTestAppID      = uuid.New()
	batchTestFunctionID = uuid.New()
)

func testEvent(id, name string) tracingv3.Event {
	return tracingv3.Event{
		AccountID:  batchTestAccountID,
		EnvID:      batchTestEnvID,
		InternalID: ulid.Make(),
		ReceivedAt: time.Now().UTC(),
		Source:     "test",
		EventID:    id,
		EventName:  name,
		EventData:  json.RawMessage(`{}`),
		EventMeta:  json.RawMessage(`{}`),
		EventV:     "1",
		EventTS:    time.Now().UTC(),
	}
}

func TestBatcherFlushesOnSize(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()

	sink := NewBatchingSink(NewDuckDBInserter(db), v3listener.WithBatchMaxSize(2), WithBatchInterval(time.Hour))
	t.Cleanup(func() { _ = sink.Close(context.Background()) })

	sink.SendEvent(context.Background(), testEvent("1", "a"))
	sink.SendEvent(context.Background(), testEvent("2", "b"))

	require.Eventually(t, func() bool {
		var count int
		row := db.QueryRowContext(context.Background(), "SELECT count(*) FROM inngest.events;")
		if err := row.Scan(&count); err != nil {
			return false
		}
		return count == 2
	}, 2*time.Second, 50*time.Millisecond)
}

func TestBatcherFlushesOnTimeout(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()

	sink := NewBatchingSink(NewDuckDBInserter(db), v3listener.WithBatchMaxSize(100), WithBatchInterval(50*time.Millisecond))
	t.Cleanup(func() { _ = sink.Close(context.Background()) })

	sink.SendEvent(context.Background(), testEvent("1", "a"))

	require.Eventually(t, func() bool {
		var count int
		row := db.QueryRowContext(context.Background(), "SELECT count(*) FROM inngest.events;")
		if err := row.Scan(&count); err != nil {
			return false
		}
		return count == 1
	}, 2*time.Second, 20*time.Millisecond)
}

func TestBatcherHandlesOptionalSpanColumnsInABatch(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()

	sink := NewBatchingSink(NewDuckDBInserter(db), v3listener.WithBatchMaxSize(2), WithBatchInterval(time.Hour))
	t.Cleanup(func() { _ = sink.Close(context.Background()) })

	base := tracingv3.Span{
		AccountID: batchTestAccountID, EnvID: batchTestEnvID,
		RunID: ulid.Make(), RunQueuedAt: time.Now().UTC(),
		AppID: batchTestAppID, AppName: "test-app",
		FunctionID: batchTestFunctionID, FunctionSlug: "test-fn",
		Name: "executor.step", StartTime: time.Now().UTC(), EndTime: time.Now().UTC(),
		TraceID: "trace-1", Attributes: json.RawMessage(`{}`),
	}

	withoutOutput := base
	withoutOutput.SpanID = "span-without-output"
	withOutput := base
	withOutput.SpanID = "span-with-output"
	withOutput.Output = json.RawMessage(`{"data":"my-output"}`)
	withOutput.ParentSpanID = "span-without-output"
	sink.SendSpan(context.Background(), withoutOutput)
	sink.SendSpan(context.Background(), withOutput)

	require.Eventually(t, func() bool {
		var count int
		row := db.QueryRowContext(context.Background(), "SELECT count(*) FROM inngest.run_trace_spans;")
		if err := row.Scan(&count); err != nil {
			return false
		}
		return count == 2
	}, 2*time.Second, 50*time.Millisecond)

	var output any
	require.NoError(t, db.QueryRowContext(context.Background(),
		"SELECT output FROM inngest.run_trace_spans WHERE span_id = 'span-with-output';",
	).Scan(&output))
	require.Equal(t, `{"data":"my-output"}`, output)

	require.NoError(t, db.QueryRowContext(context.Background(),
		"SELECT output FROM inngest.run_trace_spans WHERE span_id = 'span-without-output';",
	).Scan(&output))
	require.Nil(t, output)

	parents := map[string]sql.NullString{}
	rows, err := db.QueryContext(context.Background(), "SELECT span_id, parent_span_id FROM inngest.run_trace_spans;")
	require.NoError(t, err)
	for rows.Next() {
		var id string
		var parent sql.NullString
		require.NoError(t, rows.Scan(&id, &parent))
		parents[id] = parent
	}
	require.NoError(t, rows.Err())
	require.Equal(t, map[string]sql.NullString{
		"span-without-output": {},
		"span-with-output":    {String: "span-without-output", Valid: true},
	}, parents)
}

// TestBatcherDrainsChannelOnStopBeforeExiting verifies buffered rows are
// drained and flushed on Close rather than dropped.
func TestBatcherDrainsChannelOnStopBeforeExiting(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()

	const n = 50
	ins := NewDuckDBInserter(db)
	// Wrap ins without Close so we can query db after sink.Close finishes.
	sink := NewBatchingSink(noCloseDuckDBInserter{ins}, v3listener.WithBatchMaxSize(n*10), WithBatchInterval(time.Hour))

	for i := 0; i < n; i++ {
		sink.SendEvent(context.Background(), testEvent(fmt.Sprintf("id-%d", i), "burst"))
	}
	require.NoError(t, sink.Close(context.Background()))

	var count int
	require.NoError(t, db.QueryRowContext(context.Background(), "SELECT count(*) FROM inngest.events;").Scan(&count))
	require.Equal(t, n, count, "every row buffered before Close must be flushed, not dropped")
}

type noCloseDuckDBInserter struct {
	ins *DuckDBInserter
}

func (n noCloseDuckDBInserter) InsertSpans(ctx context.Context, spans []tracingv3.Span) error {
	return n.ins.InsertSpans(ctx, spans)
}
func (n noCloseDuckDBInserter) InsertEvents(ctx context.Context, events []tracingv3.Event) error {
	return n.ins.InsertEvents(ctx, events)
}
func (n noCloseDuckDBInserter) InsertRunMetadata(ctx context.Context, entries []tracingv3.RunMetadata) error {
	return n.ins.InsertRunMetadata(ctx, entries)
}
func (n noCloseDuckDBInserter) IsRetryableFlushError(err error) bool {
	return n.ins.IsRetryableFlushError(err)
}
func (n noCloseDuckDBInserter) IsDisabledFlushError(err error) bool {
	return n.ins.IsDisabledFlushError(err)
}

type disabledDriver struct{ attempts atomic.Int64 }

func (d *disabledDriver) Open(string) (driver.Conn, error) { return &disabledConn{drv: d}, nil }

type disabledConn struct{ drv *disabledDriver }

func (c *disabledConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not supported") }
func (c *disabledConn) Close() error                        { return nil }
func (c *disabledConn) Begin() (driver.Tx, error)           { return nil, errors.New("not supported") }
func (c *disabledConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	c.drv.attempts.Add(1)
	return nil, duckdbdriver.ErrDisabled
}

func TestBatcherStopsFlushingOnceDriverDisabled(t *testing.T) {
	drv := &disabledDriver{}
	name := fmt.Sprintf("duckdb-disabled-test-%d", time.Now().UnixNano())
	sql.Register(name, drv)

	db, err := sql.Open(name, "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	sink := NewBatchingSink(NewDuckDBInserter(db), v3listener.WithBatchMaxSize(1), WithBatchInterval(10*time.Millisecond))
	t.Cleanup(func() { _ = sink.Close(context.Background()) })

	sink.SendEvent(context.Background(), testEvent("1", "a"))
	require.Eventually(t, func() bool { return drv.attempts.Load() == 1 }, 2*time.Second, 10*time.Millisecond)

	sink.SendEvent(context.Background(), testEvent("2", "b"))
	time.Sleep(100 * time.Millisecond)
	require.Equal(t, int64(1), drv.attempts.Load())
}

var errConflict = fmt.Errorf("%w: TransactionContext Error: Failed to commit: Failed to commit Iceberg transaction: Request to 'http://127.0.0.1:12345/v1' returned a non-200 status code (Conflict_409).", duckdbdriver.ErrStatementFailed)

func TestRetryableFlushError(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"iceberg conflict", errConflict, true},
		{"iceberg catalog 5xx", fmt.Errorf("%w: TransactionContext Error: Failed to commit: Failed to commit Iceberg transaction: Request to 'http://127.0.0.1:12345/v1' returned a non-200 status code (InternalServerError_500).", duckdbdriver.ErrStatementFailed), false},
		{"duckdb conflict", fmt.Errorf("%w: TransactionContext Error: Catalog write-write conflict on create with \"runs\"", duckdbdriver.ErrStatementFailed), true},
		{"aborted txn", fmt.Errorf("%w: TransactionContext Error: Current transaction is aborted (please ROLLBACK)", duckdbdriver.ErrStatementFailed), true},
		{"constraint", fmt.Errorf("%w: Constraint Error: NOT NULL constraint failed: runs.status", duckdbdriver.ErrStatementFailed), false},
		{"transport", errors.New("duckdb: quack prepare: connection reset by peer"), false},
		{"transport mentioning conflict", errors.New("Transaction conflict, then EOF"), false},
		{"timeout", context.DeadlineExceeded, false},
		{"disabled", fmt.Errorf("%w: boom", duckdbdriver.ErrDisabled), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, retryableFlushError(tc.err))
		})
	}
}

type flakyInserter struct {
	next  *DuckDBInserter
	mu    sync.Mutex
	errs  []error
	calls int
}

func (f *flakyInserter) InsertSpans(ctx context.Context, spans []tracingv3.Span) error {
	return f.next.InsertSpans(ctx, spans)
}
func (f *flakyInserter) InsertRunMetadata(ctx context.Context, entries []tracingv3.RunMetadata) error {
	return f.next.InsertRunMetadata(ctx, entries)
}
func (f *flakyInserter) InsertEvents(ctx context.Context, events []tracingv3.Event) error {
	f.mu.Lock()
	f.calls++
	var err error
	if len(f.errs) > 0 {
		err, f.errs = f.errs[0], f.errs[1:]
	}
	f.mu.Unlock()
	if err != nil {
		return err
	}
	return f.next.InsertEvents(ctx, events)
}
func (f *flakyInserter) IsRetryableFlushError(err error) bool {
	return f.next.IsRetryableFlushError(err)
}
func (f *flakyInserter) IsDisabledFlushError(err error) bool {
	return f.next.IsDisabledFlushError(err)
}
func (f *flakyInserter) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func countEvents(t *testing.T, db *sql.DB) int {
	var n int
	require.NoError(t, db.QueryRowContext(context.Background(), "SELECT count(*) FROM inngest.events;").Scan(&n))
	return n
}

func TestBatcherRetriesTransientFlushFailureWithoutDuplicates(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()

	ins := &flakyInserter{next: NewDuckDBInserter(db), errs: []error{errConflict, errConflict}}
	sink := NewBatchingSink(
		ins,
		v3listener.WithBatchMaxSize(2),
		WithBatchInterval(time.Hour),
		v3listener.WithRetryBounds(5, 5*time.Millisecond, 20*time.Millisecond),
	)
	t.Cleanup(func() { _ = sink.Close(context.Background()) })

	sink.SendEvent(context.Background(), testEvent("1", "a"))
	sink.SendEvent(context.Background(), testEvent("2", "b"))

	require.Eventually(t, func() bool { return countEvents(t, db) == 2 }, 5*time.Second, 20*time.Millisecond)
	require.Equal(t, 3, ins.callCount(), "2 conflicts then a success")

	time.Sleep(100 * time.Millisecond)
	require.Equal(t, 2, countEvents(t, db))
}
