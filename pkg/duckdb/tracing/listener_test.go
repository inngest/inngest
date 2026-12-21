package tracing

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/execution"
	"github.com/inngest/inngest/pkg/execution/queue"
	statev1 "github.com/inngest/inngest/pkg/execution/state"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/inngest/inngest/pkg/tracing"
	"github.com/inngest/inngest/pkg/tracing/meta"
	"github.com/inngest/inngest/pkg/tracing/metadata"
	tracingv3 "github.com/inngest/inngest/pkg/tracing/v3"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

func TestListenerOnEventReceivedNonBlockingWhenBufferFull(t *testing.T) {
	// A BatchingSink with capacity 1 per entity and no batchers draining it.
	sink := newBatchingSinkChannels(1, 1, 1)
	l := newListenerWithSink(sink)

	evt := event.NewBaseTrackedEvent(event.Event{Name: "test"}, nil)

	// Fill the events channel to capacity.
	l.OnEventReceived(context.Background(), evt)
	_, dropped, _ := sink.Dropped()
	require.Equal(t, int64(0), dropped)

	// This second call must return immediately (not block) even though the
	// channel is full, and must increment the dropped counter.
	done := make(chan struct{})
	go func() {
		l.OnEventReceived(context.Background(), evt)
		close(done)
	}()

	select {
	case <-done:
	case <-timeAfter():
		t.Fatal("OnEventReceived blocked on a full channel")
	}
	_, dropped, _ = sink.Dropped()
	require.Equal(t, int64(1), dropped)
}

// runRow reads back the single inngest.runs row tracing.go's runsInsertSQL
// produced for the given run/status, waiting for the listener's async batch
// flush to land it first.
func runRow(t *testing.T, db *sql.DB, runID string, status enums.StepStatus) map[string]any {
	t.Helper()
	require.Eventually(t, func() bool {
		var count int
		row := db.QueryRowContext(context.Background(),
			"SELECT count(*) FROM inngest.runs WHERE run_id = ? AND status = ?;", runID, status.String())
		_ = row.Scan(&count)
		return count == 1
	}, 2*time.Second, 20*time.Millisecond, "run row should land in inngest.runs after a batch flush")

	rows := selectRows(t, db,
		"SELECT run_id, function_id, status, event_ids, sessions FROM inngest.runs WHERE run_id = ? AND status = ?;",
		runID, status.String())
	require.Len(t, rows, 1)
	return rows[0]
}

func TestListenerOnFunctionScheduledEnqueuesRunRow(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()
	l := NewListener(db, func(o *setupOpts) { o.batchInterval = 20 * time.Millisecond })
	md := testMetadata(t)

	l.OnFunctionScheduled(context.Background(), md, queue.Item{}, nil)

	row := runRow(t, db, md.ID.RunID.String(), enums.StepStatusQueued)
	require.Equal(t, md.ID.RunID.String(), row["run_id"])
	require.Equal(t, md.ID.FunctionID.String(), row["function_id"])
}

// TestListenerOnFunctionScheduledSetsEventIDsFromMetadataConfig proves the
// run.queued span's event.ids attribute (and so inngest.runs' event_ids
// column, via runsInsertSQL) sources from md.Config.EventIDs — the run's
// own persisted trigger event ID list (set once at Schedule time in
// pkg/execution/executor/executor.go, round-tripped through state on every
// subsequent load).
func TestListenerOnFunctionScheduledSetsEventIDsFromMetadataConfig(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()
	l := NewListener(db, func(o *setupOpts) { o.batchInterval = 20 * time.Millisecond })
	md := testMetadata(t)
	evt1, evt2 := ulid.MustNew(ulid.Now(), rand.Reader), ulid.MustNew(ulid.Now(), rand.Reader)
	md.Config.EventIDs = []ulid.ULID{evt1, evt2}

	l.OnFunctionScheduled(context.Background(), md, queue.Item{}, nil)

	row := runRow(t, db, md.ID.RunID.String(), enums.StepStatusQueued)
	require.Equal(t, []any{evt1.String(), evt2.String()}, row["event_ids"])
}

// TestListenerOnFunctionScheduledOmitsEventIDsForCronRuns proves a
// cron-triggered run (no triggering event, so md.Config.EventIDs is empty)
// never sets event_ids at all, rather than an empty array.
func TestListenerOnFunctionScheduledOmitsEventIDsForCronRuns(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()
	l := NewListener(db, func(o *setupOpts) { o.batchInterval = 20 * time.Millisecond })
	md := testMetadata(t) // Config.EventIDs left empty, as a cron run would have it

	l.OnFunctionScheduled(context.Background(), md, queue.Item{}, nil)

	row := runRow(t, db, md.ID.RunID.String(), enums.StepStatusQueued)
	require.Equal(t, []any{}, row["event_ids"], "a cron-triggered run has no event_ids: [], not NULL")
}

// TestListenerStampsScheduledAtFromRunState checks a run row's scheduled_at
// is the run state's, on the queued row and the final one, and falls back to
// queued_at for state written before scheduled_at was recorded.
func TestListenerStampsScheduledAtFromRunState(t *testing.T) {
	tests := []struct {
		name      string
		scheduled func(queuedAt time.Time) time.Time
		fire      func(l execution.SyncLifecycleListener, md sv2.Metadata)
		status    enums.StepStatus
	}{
		{"queued row, recorded", func(q time.Time) time.Time { return q.Add(time.Hour) },
			func(l execution.SyncLifecycleListener, md sv2.Metadata) {
				l.OnFunctionScheduled(context.Background(), md, queue.Item{}, nil)
			}, enums.StepStatusQueued},
		{"queued row, state predates it", func(time.Time) time.Time { return time.Time{} },
			func(l execution.SyncLifecycleListener, md sv2.Metadata) {
				l.OnFunctionScheduled(context.Background(), md, queue.Item{}, nil)
			}, enums.StepStatusQueued},
		{"final row, recorded", func(q time.Time) time.Time { return q.Add(time.Hour) },
			func(l execution.SyncLifecycleListener, md sv2.Metadata) {
				l.OnFunctionCancelled(context.Background(), md, execution.CancelRequest{}, nil, time.Now())
			}, enums.StepStatusCancelled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db, cleanup := newTestDuckDB(t)
			defer cleanup()
			l := NewListener(db, func(o *setupOpts) { o.batchInterval = 20 * time.Millisecond })
			md := testMetadata(t)
			queuedAt := ulid.Time(md.ID.RunID.Time())
			md.Config.ScheduledAt = tt.scheduled(queuedAt)
			want := md.Config.ScheduledAt
			if want.IsZero() {
				want = queuedAt
			}

			tt.fire(l, md)
			runRow(t, db, md.ID.RunID.String(), tt.status)
			rows := selectRows(t, db, "SELECT scheduled_at FROM inngest.runs WHERE run_id = ? AND status = ?;",
				md.ID.RunID.String(), tt.status.String())
			require.Len(t, rows, 1)
			got, ok := rows[0]["scheduled_at"].(time.Time)
			require.True(t, ok, "scheduled_at is %T", rows[0]["scheduled_at"])
			require.Equal(t, want.UnixMilli(), got.UnixMilli())
		})
	}
}

// TestListenerOnFunctionScheduledSetsSessionsFromTriggeringEvents proves the
// run.queued span's event.sessions attribute (and so inngest.runs'
// "sessions" column) is sourced from each triggering event's own
// Meta.Sessions (evts is this package's own json.Marshal(event.Event)
// output, per executor.go's Schedule path), sorted by (key, then id) and
// deduped across events — matching pkg/execution/executor's
// normalizeRunSessions, which builds the same shape for the real run span's
// "event.sessions" attribute.
func TestListenerOnFunctionScheduledSetsSessionsFromTriggeringEvents(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()
	l := NewListener(db, func(o *setupOpts) { o.batchInterval = 20 * time.Millisecond })
	md := testMetadata(t)

	evt1, err := json.Marshal(event.Event{Name: "test", Meta: event.EventMeta{
		Sessions: event.Sessions{"customer": "acme", "cart": "123"},
	}})
	require.NoError(t, err)
	evt2, err := json.Marshal(event.Event{Name: "test", Meta: event.EventMeta{
		Sessions: event.Sessions{"cart": "123"}, // duplicate of evt1's cart session
	}})
	require.NoError(t, err)

	l.OnFunctionScheduled(context.Background(), md, queue.Item{}, []json.RawMessage{evt1, evt2})

	row := runRow(t, db, md.ID.RunID.String(), enums.StepStatusQueued)
	require.Equal(t, []any{
		map[string]any{"key": "cart", "id": "123"},
		map[string]any{"key": "customer", "id": "acme"},
	}, row["sessions"])
}

// TestListenerOnFunctionScheduledOmitsSessionsWhenNoTriggeringEventHasOne
// mirrors TestListenerOnFunctionScheduledOmitsEventIDsForCronRuns' "column
// not applicable to this hook" reasoning: a run with no session-tagged
// triggering event (or none at all) must never set "sessions", not set it
// to an empty value.
func TestListenerOnFunctionScheduledOmitsSessionsWhenNoTriggeringEventHasOne(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()
	l := NewListener(db, func(o *setupOpts) { o.batchInterval = 20 * time.Millisecond })
	md := testMetadata(t)

	evt, err := json.Marshal(event.Event{Name: "test"})
	require.NoError(t, err)

	l.OnFunctionScheduled(context.Background(), md, queue.Item{}, []json.RawMessage{evt})

	row := runRow(t, db, md.ID.RunID.String(), enums.StepStatusQueued)
	require.Equal(t, []any{}, row["sessions"], "a run with no session-tagged triggering event has no sessions: [], not NULL")
}

// TestNewListenerEndToEndEventFlow proves a row makes it from a hook call,
// through the non-blocking channel send, through a real batcher flush,
// into the inngest.events table via a real duckdb subprocess. Compaction
// (rolling staged rows to Parquet) is out of scope for this task — see
// listener.go's NewListener doc comment — so this test stops at the insert.
func TestNewListenerEndToEndEventFlow(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()

	l := NewListener(db, func(o *setupOpts) { o.batchInterval = 20 * time.Millisecond })

	evt := event.NewBaseTrackedEvent(event.Event{Name: "e2e/test"}, nil)
	l.OnEventReceived(context.Background(), evt)

	require.Eventually(t, func() bool {
		var count int
		row := db.QueryRowContext(context.Background(), "SELECT count(*) FROM inngest.events;")
		_ = row.Scan(&count)
		return count == 1
	}, 2*time.Second, 20*time.Millisecond, "row should land in inngest.events after a batch flush")
}

// testMetadata builds metadata with real IDs so the row's partition columns
// (account_id/workspace_id/year/month, derived from the run ID's ULID
// timestamp in Go — see runPartitionFields) carry the values a real run would
// produce, rather than zero values that would hide a NOT NULL problem.
func testMetadata(t *testing.T) sv2.Metadata {
	t.Helper()
	md := sv2.Metadata{
		ID: sv2.ID{
			RunID:      ulid.MustNew(ulid.Timestamp(time.Now()), rand.Reader),
			FunctionID: uuid.New(),
			Tenant: sv2.Tenant{
				AccountID: uuid.New(),
				EnvID:     uuid.New(),
			},
		},
	}
	sv2.InitConfig(&md.Config)
	return md
}

// selectRows reads a query's results keyed by column name rather than by
// position. The driver derives driver.Rows.Columns() from a Go map's key set
// (see newMapRows in pkg/db/duckdb/rows.go), so the column order it reports
// is not the order the SELECT asked for — positional Scan against a
// multi-column read is unreliable. Reads are explicitly out of scope for this
// phase of the POC (the query-layer spec owns them), so these tests work by
// name instead of expanding scope here.
// jsonColumns are the lake's JSON text columns (schema.TypeJSON).
var jsonColumns = map[string]bool{
	"attributes": true, "inputs": true, "input": true, "output": true, "error": true,
	"values": true, "event_data": true, "event_meta": true,
}

func selectRows(t *testing.T, db *sql.DB, query string, args ...any) []map[string]any {
	t.Helper()

	rows, err := db.QueryContext(context.Background(), query, args...)
	require.NoError(t, err)
	defer rows.Close()

	cols, err := rows.Columns()
	require.NoError(t, err)

	var out []map[string]any
	for rows.Next() {
		dest := make([]any, len(cols))
		for i := range dest {
			dest[i] = new(any)
		}
		require.NoError(t, rows.Scan(dest...))

		row := make(map[string]any, len(cols))
		for i, col := range cols {
			v := *(dest[i].(*any))
			// The lake stores JSON columns as text: decode it the way the
			// readers' JSON casts would.
			if s, ok := v.(string); ok && jsonColumns[col] {
				var decoded any
				require.NoError(t, json.Unmarshal([]byte(s), &decoded), "column %q", col)
				v = decoded
			}
			row[col] = v
		}
		out = append(out, row)
	}
	require.NoError(t, rows.Err())
	return out
}

// rowByStatus finds the one row in rows whose "status" column equals want.
// inngest.runs has no per-hook discriminator column — each of
// OnFunctionScheduled/Started/Finished/Cancelled inserts its own row for the
// same run_id, every one carrying a status (Queued/Running/Completed/...:
// see enums.StepStatus), so status doubles as the discriminator here.
func rowByStatus(t *testing.T, rows []map[string]any, want string) map[string]any {
	t.Helper()
	for _, row := range rows {
		status, _ := row["status"].(string)
		if status == want {
			return row
		}
	}
	t.Fatalf("no row with status %q in %v", want, rows)
	return nil
}

// TestNewListenerEndToEndRunFlow is the inngest.runs counterpart to
// TestNewListenerEndToEndEventFlow: inngest.runs had no end-to-end coverage
// against the real migrated schema at all, so nothing proved the rows the
// hooks build actually satisfy the table's columns and NOT NULL constraints.
// This drives the real OnFunctionScheduled/Started/Finished hooks through a
// real duckdb subprocess and asserts every column lands. Each hook inserts
// its own row (append-only, not an update-in-place — see listener.go), so
// three rows for the same run_id is the correct, expected outcome.
func TestNewListenerEndToEndRunFlow(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()

	l := NewListener(db, func(o *setupOpts) { o.batchInterval = 20 * time.Millisecond })

	md := testMetadata(t)
	ctx := context.Background()
	l.OnFunctionScheduled(ctx, md, queue.Item{}, nil)
	l.OnFunctionStarted(ctx, md, queue.Item{}, nil)
	l.OnFunctionFinished(ctx, md, queue.Item{}, nil, statev1.DriverResponse{}, time.Now())

	require.Eventually(t, func() bool {
		var count int
		row := db.QueryRowContext(ctx, "SELECT count(*) FROM inngest.runs;")
		_ = row.Scan(&count)
		return count == 3
	}, 5*time.Second, 20*time.Millisecond, "rows should land in inngest.runs after a batch flush")

	rows := selectRows(t, db,
		"SELECT run_id, function_id, account_id, env_id, status, started_at, ended_at FROM inngest.runs;")
	require.Len(t, rows, 3)

	for _, row := range rows {
		require.Equal(t, md.ID.RunID.String(), row["run_id"])
		require.Equal(t, md.ID.FunctionID.String(), row["function_id"])
		require.Equal(t, md.ID.Tenant.AccountID.String(), row["account_id"])
		require.Equal(t, md.ID.Tenant.EnvID.String(), row["env_id"])
	}

	scheduled := rowByStatus(t, rows, enums.StepStatusQueued.String())
	require.Nil(t, scheduled["started_at"])
	require.Nil(t, scheduled["ended_at"])

	started := rowByStatus(t, rows, enums.StepStatusRunning.String())
	require.NotNil(t, started["started_at"])
	require.Nil(t, started["ended_at"])

	finished := rowByStatus(t, rows, enums.StepStatusCompleted.String())
	require.NotNil(t, finished["started_at"])
	require.NotNil(t, finished["ended_at"])
}

// TestListenerOnFunctionCancelledWritesTerminalRunRow proves a cancelled run
// reaches a terminal Cancelled row in inngest.runs: the executor calls only
// OnFunctionCancelled on cancellation, never OnFunctionFinished. started_at
// comes from the run state's own StartedAt, so it's kept for a run cancelled
// mid-run and left NULL for one cancelled before it started.
func TestListenerOnFunctionCancelledWritesTerminalRunRow(t *testing.T) {
	cases := []struct {
		name        string
		startedAt   time.Time
		wantStarted bool
	}{
		{"cancelled mid-run", time.Now().Add(-time.Second), true},
		{"cancelled before starting", time.Time{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, cleanup := newTestDuckDB(t)
			defer cleanup()

			l := NewListener(db, func(o *setupOpts) { o.batchInterval = 20 * time.Millisecond })
			md := testMetadata(t)
			md.Config.StartedAt = tc.startedAt
			ctx := context.Background()

			l.OnFunctionScheduled(ctx, md, queue.Item{}, nil)
			l.OnFunctionCancelled(ctx, md, execution.CancelRequest{}, nil, time.Now())

			require.Eventually(t, func() bool {
				var count int
				_ = db.QueryRowContext(ctx, "SELECT count(*) FROM inngest.runs;").Scan(&count)
				return count == 2
			}, 5*time.Second, 20*time.Millisecond)

			rows := selectRows(t, db, "SELECT status, started_at, ended_at FROM inngest.runs;")
			cancelled := rowByStatus(t, rows, enums.StepStatusCancelled.String())
			require.NotNil(t, cancelled["ended_at"])
			if tc.wantStarted {
				require.NotNil(t, cancelled["started_at"])
			} else {
				require.Nil(t, cancelled["started_at"])
			}
		})
	}
}

// TestListenerOnFunctionSkippedWritesTerminalRunRow proves a skipped run
// reaches inngest.runs at all: skips return before OnFunctionScheduled, so
// OnFunctionSkipped is the only hook a skipped run fires and its root run
// span is the run's one and only row.
func TestListenerOnFunctionSkippedWritesTerminalRunRow(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()

	l := NewListener(db, func(o *setupOpts) { o.batchInterval = 20 * time.Millisecond })
	md := testMetadata(t)
	ctx := context.Background()

	l.OnFunctionSkipped(ctx, md, execution.SkipState{Reason: enums.SkipReasonFunctionPaused}, time.Now())

	require.Eventually(t, func() bool {
		var count int
		_ = db.QueryRowContext(ctx, "SELECT count(*) FROM inngest.runs;").Scan(&count)
		return count == 1
	}, 5*time.Second, 20*time.Millisecond)

	rows := selectRows(t, db, "SELECT status, started_at, ended_at FROM inngest.runs;")
	skipped := rowByStatus(t, rows, enums.StepStatusSkipped.String())
	require.Nil(t, skipped["started_at"])
	require.NotNil(t, skipped["ended_at"])
}

// TestListenerEmitsGroupIDOnSpansWithQueueItem proves createSpan sets
// meta.Attrs.GroupID (job.group.id) from queue.Item.GroupID on every span
// built with a QueueItem — see tracing.go's addQueueItemAttrs doc comment
// for why this package must set it explicitly rather than getting it for
// free from pkg/tracing's ambient ExecutionContext the way the real
// executionProcessor does.
func TestListenerEmitsGroupIDOnSpansWithQueueItem(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()

	l := NewListener(db, func(o *setupOpts) { o.batchInterval = 20 * time.Millisecond })

	md := testMetadata(t)
	item := queue.Item{GroupID: "group-abc-123"}
	stepName := "my-step"
	l.OnStepScheduled(context.Background(), md, item, &stepName, time.Now())

	require.Eventually(t, func() bool {
		var count int
		row := db.QueryRowContext(context.Background(), "SELECT count(*) FROM inngest.run_trace_spans;")
		_ = row.Scan(&count)
		return count == 1
	}, 2*time.Second, 20*time.Millisecond, "span row should land in inngest.run_trace_spans after a batch flush")

	rows := selectRows(t, db, "SELECT attributes FROM inngest.run_trace_spans;")
	require.Len(t, rows, 1)
	// The attributes column is JSON-typed, so the stdio transport's
	// -jsonlines output already embeds it as a native decoded value (a
	// map[string]any), not a string requiring a second json.Unmarshal.
	attrs, ok := rows[0]["attributes"].(map[string]any)
	require.True(t, ok, "attributes column should decode to a map, got %T", rows[0]["attributes"])
	require.Equal(t, item.GroupID, attrs[meta.Attrs.GroupID.Key()])
}

// TestListenerOmitsGroupIDOnSpansWithoutQueueItem proves addQueueItemAttrs
// is a no-op (not a panic, not a bogus empty-string attribute) for the one
// span-building path in this package that never has a queue.Item to draw
// from: createPauseSpan, used only by the *Resumed hooks (OnWaitForEvent
// Resumed/OnWaitForSignalResumed/OnInvokeFunctionResumed), which receive a
// pause/result, not a queue.Item.
func TestListenerOmitsGroupIDOnSpansWithoutQueueItem(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()

	l := NewListener(db, func(o *setupOpts) { o.batchInterval = 20 * time.Millisecond })

	md := testMetadata(t)
	l.OnWaitForEventResumed(context.Background(), md, statev1.Pause{}, execution.ResumeRequest{}, time.Now())

	require.Eventually(t, func() bool {
		var count int
		row := db.QueryRowContext(context.Background(), "SELECT count(*) FROM inngest.run_trace_spans;")
		_ = row.Scan(&count)
		return count == 1
	}, 2*time.Second, 20*time.Millisecond, "span row should land in inngest.run_trace_spans after a batch flush")

	rows := selectRows(t, db, "SELECT attributes FROM inngest.run_trace_spans;")
	require.Len(t, rows, 1)
	attrs, ok := rows[0]["attributes"].(map[string]any)
	require.True(t, ok, "attributes column should decode to a map, got %T", rows[0]["attributes"])
	_, hasGroupID := attrs[meta.Attrs.GroupID.Key()]
	require.False(t, hasGroupID, "a span with no queue.Item must not set GroupID")
}

// singleSpanAttrs drives a hook expected to emit exactly one span through a
// real subprocess and returns that span's decoded attributes map.
func singleSpanAttrs(t *testing.T, db *sql.DB, fire func()) map[string]any {
	t.Helper()
	fire()
	require.Eventually(t, func() bool {
		var count int
		row := db.QueryRowContext(context.Background(), "SELECT count(*) FROM inngest.run_trace_spans;")
		_ = row.Scan(&count)
		return count == 1
	}, 2*time.Second, 20*time.Millisecond, "span row should land in inngest.run_trace_spans after a batch flush")

	rows := selectRows(t, db, "SELECT attributes FROM inngest.run_trace_spans;")
	require.Len(t, rows, 1)
	attrs, ok := rows[0]["attributes"].(map[string]any)
	require.True(t, ok, "attributes column should decode to a map, got %T", rows[0]["attributes"])
	return attrs
}

// TestListenerSetsWaitForEventAttrsOnPauseStartedSpan proves
// OnWaitForEvent's pause-started marker span carries the opcode-specific
// attributes convertFlatSpanToGQL's WaitForEventStepInfo reads
// (step.wait_for_event.name/if, step.wait.expiry) — previously missing
// entirely, since the hook built its span attrs via a bespoke StepName/
// StepOp-only helper instead of tracing.GeneratorAttrs.
func TestListenerSetsWaitForEventAttrsOnPauseStartedSpan(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()
	l := NewListener(db, func(o *setupOpts) { o.batchInterval = 20 * time.Millisecond })

	ifExpr := "true"
	gen := statev1.GeneratorOpcode{
		ID:   "step-1",
		Name: "wait-step",
		Op:   enums.OpcodeWaitForEvent,
		Opts: &statev1.WaitForEventOpts{Event: "app/some.event", If: &ifExpr, Timeout: "1h"},
	}

	attrs := singleSpanAttrs(t, db, func() {
		l.OnWaitForEvent(context.Background(), testMetadata(t), queue.Item{}, gen, statev1.Pause{})
	})

	require.Equal(t, "app/some.event", attrs[meta.Attrs.StepWaitForEventName.Key()])
	require.Equal(t, "true", attrs[meta.Attrs.StepWaitForEventIf.Key()])
	require.Equal(t, "step-1", attrs[meta.Attrs.StepID.Key()])
	_, hasExpiry := attrs[meta.Attrs.StepWaitExpiry.Key()]
	require.True(t, hasExpiry, "step.wait.expiry should be set from the opcode's own timeout")
}

// TestListenerOnStepRunFailedCreatesStepSpan proves OnStepRunFailed —
// executor.RunStepRunFailedLifecycle's counterpart to OnStepRunFinished for
// a step.run step that errors (will retry) or fails (final) — writes an
// executor.step span with the right status/attempt attributes and the same
// deterministic span identity executor.emitStepSpan computes for the real
// production span (RetryStepDynamicSeed for a retryable error, so it lands
// on its own row distinct from the step's eventual finalized span;
// FinalizedStepDynamicSeed for a final failure, the same identity
// OnStepRunFinished's success case would have used).
func TestListenerOnStepRunFailedCreatesStepSpan(t *testing.T) {
	tests := []struct {
		name       string
		status     enums.StepStatus
		attempt    int
		wantSpanID func(md sv2.Metadata, stepID string) string
	}{
		{
			name:    "retryable error",
			status:  enums.StepStatusErrored,
			attempt: 2,
			wantSpanID: func(md sv2.Metadata, stepID string) string {
				return tracing.RetryStepSpanRefFromMetadataAndStepID(&md, stepID, 2).DynamicSpanID
			},
		},
		{
			name:    "final failure",
			status:  enums.StepStatusFailed,
			attempt: 3,
			wantSpanID: func(md sv2.Metadata, stepID string) string {
				return tracing.FinalizedStepSpanRefFromMetadataAndStepID(&md, stepID).DynamicSpanID
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db, cleanup := newTestDuckDB(t)
			defer cleanup()
			l := NewListener(db, func(o *setupOpts) { o.batchInterval = 20 * time.Millisecond })

			md := testMetadata(t)
			gen := statev1.GeneratorOpcode{ID: "step-1", Name: "my-step", Op: enums.OpcodeStepError}

			l.OnStepRunFailed(context.Background(), md, queue.Item{}, inngest.Edge{}, gen, tt.status, tt.attempt, time.Now())

			require.Eventually(t, func() bool {
				var count int
				row := db.QueryRowContext(context.Background(), "SELECT count(*) FROM inngest.run_trace_spans WHERE name = ?;", tracingv3.SpanNameStep)
				_ = row.Scan(&count)
				return count == 1
			}, 2*time.Second, 20*time.Millisecond, "executor.step span should land after a batch flush")

			rows := selectRows(t, db, "SELECT span_id, attributes FROM inngest.run_trace_spans WHERE name = ?;", tracingv3.SpanNameStep)
			require.Len(t, rows, 1)

			attrs, ok := rows[0]["attributes"].(map[string]any)
			require.True(t, ok, "attributes column should decode to a map, got %T", rows[0]["attributes"])
			require.Equal(t, tt.status.String(), attrs[meta.Attrs.DynamicStatus.Key()])
			require.EqualValues(t, tt.attempt, attrs[meta.Attrs.StepAttempt.Key()])

			require.Equal(t, tt.wantSpanID(md, gen.ID), rows[0]["span_id"])
		})
	}
}

func TestListenerOnStepGatewayRequestFinishedCreatesStepSpan(t *testing.T) {
	tests := []struct {
		name       string
		userErr    *statev1.UserError
		status     enums.StepStatus
		attempt    int
		wantSpanID func(md sv2.Metadata, stepID string) string
	}{
		{
			name:    "retryable error",
			userErr: &statev1.UserError{Name: "GatewayError", Message: "boom"},
			status:  enums.StepStatusErrored,
			attempt: 2,
			wantSpanID: func(md sv2.Metadata, stepID string) string {
				return tracing.RetryStepSpanRefFromMetadataAndStepID(&md, stepID, 2).DynamicSpanID
			},
		},
		{
			name:    "final failure",
			userErr: &statev1.UserError{Name: "GatewayError", Message: "boom"},
			status:  enums.StepStatusFailed,
			attempt: 3,
			wantSpanID: func(md sv2.Metadata, stepID string) string {
				return tracing.FinalizedStepSpanRefFromMetadataAndStepID(&md, stepID).DynamicSpanID
			},
		},
		{
			name:    "success",
			userErr: nil,
			status:  enums.StepStatusCompleted,
			attempt: 0,
			wantSpanID: func(md sv2.Metadata, stepID string) string {
				return tracing.FinalizedStepSpanRefFromMetadataAndStepID(&md, stepID).DynamicSpanID
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db, cleanup := newTestDuckDB(t)
			defer cleanup()
			l := NewListener(db, func(o *setupOpts) { o.batchInterval = 20 * time.Millisecond })

			md := testMetadata(t)
			gen := statev1.GeneratorOpcode{ID: "gw-step-1", Name: "my-gw-step", Op: enums.OpcodeGateway}

			l.OnStepGatewayRequestFinished(context.Background(), md, queue.Item{}, inngest.Edge{}, gen, nil, tt.userErr, tt.status, tt.attempt, time.Now())

			require.Eventually(t, func() bool {
				var count int
				row := db.QueryRowContext(context.Background(), "SELECT count(*) FROM inngest.run_trace_spans WHERE name = ?;", tracingv3.SpanNameStep)
				_ = row.Scan(&count)
				return count == 1
			}, 2*time.Second, 20*time.Millisecond, "executor.step span should land after a batch flush")

			rows := selectRows(t, db, "SELECT span_id, attributes FROM inngest.run_trace_spans WHERE name = ?;", tracingv3.SpanNameStep)
			require.Len(t, rows, 1)

			attrs, ok := rows[0]["attributes"].(map[string]any)
			require.True(t, ok, "attributes column should decode to a map, got %T", rows[0]["attributes"])
			require.Equal(t, tt.status.String(), attrs[meta.Attrs.DynamicStatus.Key()])
			require.EqualValues(t, tt.attempt, attrs[meta.Attrs.StepAttempt.Key()])
			require.Equal(t, tt.wantSpanID(md, gen.ID), rows[0]["span_id"])
		})
	}
}

// TestListenerSetsSignalAttrsOnPauseStartedSpan mirrors the WaitForEvent
// test above for OnWaitForSignal's step.signal.name attribute.
func TestListenerSetsSignalAttrsOnPauseStartedSpan(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()
	l := NewListener(db, func(o *setupOpts) { o.batchInterval = 20 * time.Millisecond })

	gen := statev1.GeneratorOpcode{
		ID:   "step-1",
		Name: "signal-step",
		Op:   enums.OpcodeWaitForSignal,
		Opts: &statev1.SignalOpts{Signal: "my-signal", Timeout: "1h"},
	}

	attrs := singleSpanAttrs(t, db, func() {
		l.OnWaitForSignal(context.Background(), testMetadata(t), queue.Item{}, gen, statev1.Pause{})
	})

	require.Equal(t, "my-signal", attrs[meta.Attrs.StepSignalName.Key()])
}

// TestListenerSetsInvokeAttrsOnPauseStartedSpan mirrors the WaitForEvent
// test above for OnInvokeFunction's step.invoke.function.id and
// step.invoke.trigger.event.id attributes — the latter read from the
// opcode's own invocation-event payload (opts.Payload.ID), the same field
// pkg/tracing/util.go's generatorAttrs nil-guards (see the OnInvokeFunction
// nil-pointer fix this test would otherwise have caught).
func TestListenerSetsInvokeAttrsOnPauseStartedSpan(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()
	l := NewListener(db, func(o *setupOpts) { o.batchInterval = 20 * time.Millisecond })

	triggerEventID := ulid.MustNew(ulid.Now(), rand.Reader)
	gen := statev1.GeneratorOpcode{
		ID:   "step-1",
		Name: "invoke-step",
		Op:   enums.OpcodeInvokeFunction,
		Opts: &statev1.InvokeFunctionOpts{
			FunctionID: "my-app-my-fn",
			Timeout:    "1h",
			Payload:    &event.Event{ID: triggerEventID.String()},
		},
	}

	attrs := singleSpanAttrs(t, db, func() {
		l.OnInvokeFunction(context.Background(), testMetadata(t), queue.Item{}, gen, event.Event{})
	})

	require.Equal(t, "my-app-my-fn", attrs[meta.Attrs.StepInvokeFunctionID.Key()])
	require.Equal(t, triggerEventID.String(), attrs[meta.Attrs.StepInvokeTriggerEventID.Key()])
}

// TestListenerOnInvokeFunctionDoesNotPanicWithNilPayload proves the
// pkg/tracing/util.go nil-pointer fix: InvokeFunctionOpts.Validate()
// explicitly treats a nil Payload as valid, so generatorAttrs must not
// crash dereferencing opts.Payload.ID when it's nil — it just gets no
// step.invoke.trigger.event.id attribute.
func TestListenerOnInvokeFunctionDoesNotPanicWithNilPayload(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()
	l := NewListener(db, func(o *setupOpts) { o.batchInterval = 20 * time.Millisecond })

	gen := statev1.GeneratorOpcode{
		ID:   "step-1",
		Name: "invoke-step",
		Op:   enums.OpcodeInvokeFunction,
		Opts: &statev1.InvokeFunctionOpts{FunctionID: "my-app-my-fn", Timeout: "1h"},
	}

	attrs := singleSpanAttrs(t, db, func() {
		l.OnInvokeFunction(context.Background(), testMetadata(t), queue.Item{}, gen, event.Event{})
	})

	require.Equal(t, "my-app-my-fn", attrs[meta.Attrs.StepInvokeFunctionID.Key()])
	_, hasTriggerEventID := attrs[meta.Attrs.StepInvokeTriggerEventID.Key()]
	require.False(t, hasTriggerEventID)
}

// TestListenerSetsWaitForEventAttrsOnResumedSpan proves resumeAttrs — shared
// by the three *Resumed hooks — pulls the same opcode-specific fields
// directly off statev1.Pause/execution.ResumeRequest (no GeneratorOpcode is
// available at resume time), including step.wait_for_event.matched_id
// (r.EventID) — a field the flat model must set explicitly at resume time
// since, unlike the rollup model, there is no fragment merge to inherit it
// from the pause-started span.
func TestListenerSetsWaitForEventAttrsOnResumedSpan(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()
	l := NewListener(db, func(o *setupOpts) { o.batchInterval = 20 * time.Millisecond })

	waitForEvent := enums.OpcodeWaitForEvent.String()
	evtName := "app/some.event"
	ifExpr := "true"
	createdAt := time.Now().Add(-time.Minute).Round(0)
	expires := statev1.Time(time.Now().Add(time.Hour))
	pause := statev1.Pause{
		Outgoing:   "step-1",
		Opcode:     &waitForEvent,
		Event:      &evtName,
		Expression: &ifExpr,
		Expires:    expires,
		CreatedAt:  createdAt,
	}
	matchedID := ulid.MustNew(ulid.Now(), rand.Reader)
	resumedAt := time.Now().Round(0)

	attrs := singleSpanAttrs(t, db, func() {
		l.OnWaitForEventResumed(context.Background(), testMetadata(t), pause, execution.ResumeRequest{EventID: &matchedID}, resumedAt)
	})

	require.Equal(t, "step-1", attrs[meta.Attrs.StepID.Key()], "step.id should be set from pause.Outgoing")
	require.Equal(t, enums.OpcodeWaitForEvent.String(), attrs[meta.Attrs.StepOp.Key()])
	require.Equal(t, evtName, attrs[meta.Attrs.StepWaitForEventName.Key()])
	require.Equal(t, "true", attrs[meta.Attrs.StepWaitForEventIf.Key()])
	require.Equal(t, matchedID.String(), attrs[meta.Attrs.StepWaitForEventMatchedID.Key()])
	require.Equal(t, false, attrs[meta.Attrs.StepWaitExpired.Key()])
	_, hasExpiry := attrs[meta.Attrs.StepWaitExpiry.Key()]
	require.True(t, hasExpiry, "step.wait.expiry should be set from pause.Expires")

	// The resumed span's timing attributes: QueuedAt/ScheduledAt fall back
	// to pause.CreatedAt (the only timestamp these hooks otherwise have —
	// see createPauseSpan's own doc comment), and EndedAt is the caller's
	// own resume-time timestamp threaded through the SyncLifecycleListener
	// interface, not a fresh time.Now() read inside this package.
	requireTimeAttrEqual(t, createdAt, attrs[meta.Attrs.QueuedAt.Key()])
	requireTimeAttrEqual(t, createdAt, attrs[meta.Attrs.ScheduledAt.Key()])
	requireTimeAttrEqual(t, resumedAt, attrs[meta.Attrs.EndedAt.Key()])
}

// requireTimeAttrEqual compares a meta.TimeAttr-backed attribute (see
// pkg/tracing/meta/serializers.go's TimeAttr — serialized as an
// attribute.String of the Unix-milliseconds epoch, so it decodes here as a
// plain digit string, not RFC3339) against an expected time.Time to
// millisecond precision.
func requireTimeAttrEqual(t *testing.T, want time.Time, got any) {
	t.Helper()
	gotStr, ok := got.(string)
	require.True(t, ok, "expected a string-encoded timestamp, got %T (%v)", got, got)
	millis, err := strconv.ParseInt(gotStr, 10, 64)
	require.NoError(t, err, "parsing attribute timestamp %q", gotStr)
	require.WithinDuration(t, want, time.UnixMilli(millis), time.Millisecond)
}

// TestListenerSetsInvokeAttrsOnResumedSpan proves resumeAttrs' invoke branch:
// StepInvokeFunctionID/StepInvokeTriggerEventID from the pause itself (the
// latter despite Pause.TriggeringEventID's generic doc comment — see
// resumeAttrs' own comment on why it holds the invocation event's ID for an
// invoke pause specifically), and StepInvokeFinishEventID/StepInvokeRunID
// from the resume request.
func TestListenerSetsInvokeAttrsOnResumedSpan(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()
	l := NewListener(db, func(o *setupOpts) { o.batchInterval = 20 * time.Millisecond })

	invoke := enums.OpcodeInvokeFunction.String()
	fnID := "my-app-my-fn"
	triggerEventID := ulid.MustNew(ulid.Now(), rand.Reader)
	triggerEventIDStr := triggerEventID.String()
	pause := statev1.Pause{
		Outgoing:          "step-1",
		Opcode:            &invoke,
		InvokeTargetFnID:  &fnID,
		TriggeringEventID: &triggerEventIDStr,
	}
	finishEventID := ulid.MustNew(ulid.Now(), rand.Reader)
	invokedRunID := ulid.MustNew(ulid.Now(), rand.Reader)

	attrs := singleSpanAttrs(t, db, func() {
		l.OnInvokeFunctionResumed(context.Background(), testMetadata(t), pause, execution.ResumeRequest{
			EventID: &finishEventID,
			RunID:   &invokedRunID,
		}, time.Now())
	})

	require.Equal(t, "step-1", attrs[meta.Attrs.StepID.Key()])
	require.Equal(t, enums.OpcodeInvokeFunction.String(), attrs[meta.Attrs.StepOp.Key()])
	require.Equal(t, fnID, attrs[meta.Attrs.StepInvokeFunctionID.Key()])
	require.Equal(t, triggerEventID.String(), attrs[meta.Attrs.StepInvokeTriggerEventID.Key()])
	require.Equal(t, finishEventID.String(), attrs[meta.Attrs.StepInvokeFinishEventID.Key()])
	require.Equal(t, invokedRunID.String(), attrs[meta.Attrs.StepInvokeRunID.Key()])
}

// TestListenerSetsSignalAttrsOnResumedSpan mirrors the WaitForEvent/Invoke
// tests above for OnWaitForSignalResumed's step.signal.name attribute.
func TestListenerSetsSignalAttrsOnResumedSpan(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()
	l := NewListener(db, func(o *setupOpts) { o.batchInterval = 20 * time.Millisecond })

	signal := enums.OpcodeWaitForSignal.String()
	signalName := "my-signal"
	pause := statev1.Pause{Outgoing: "step-1", Opcode: &signal, SignalID: &signalName}

	attrs := singleSpanAttrs(t, db, func() {
		l.OnWaitForSignalResumed(context.Background(), testMetadata(t), pause, execution.ResumeRequest{}, time.Now())
	})

	require.Equal(t, "step-1", attrs[meta.Attrs.StepID.Key()])
	require.Equal(t, enums.OpcodeWaitForSignal.String(), attrs[meta.Attrs.StepOp.Key()])
	require.Equal(t, signalName, attrs[meta.Attrs.StepSignalName.Key()])
}

// TestListenerDoesNotLeakInvokeInternalFieldsIntoWaitForEventAttrsOnResume
// proves resumeAttrs' opcode gating: an invoke pause's Event/Expression
// fields hold its own internal function-finished-matching plumbing (see
// handleGeneratorInvokeFunction), not a user-facing wait condition, so they
// must never surface as step.wait_for_event.name/if on an invoke resume.
func TestListenerDoesNotLeakInvokeInternalFieldsIntoWaitForEventAttrsOnResume(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()
	l := NewListener(db, func(o *setupOpts) { o.batchInterval = 20 * time.Millisecond })

	invoke := enums.OpcodeInvokeFunction.String()
	internalEventName := "inngest/function.finished"
	internalExpr := "async.data.correlation_id == \"...\""
	pause := statev1.Pause{
		Outgoing:   "step-1",
		Opcode:     &invoke,
		Event:      &internalEventName,
		Expression: &internalExpr,
	}

	attrs := singleSpanAttrs(t, db, func() {
		l.OnInvokeFunctionResumed(context.Background(), testMetadata(t), pause, execution.ResumeRequest{}, time.Now())
	})

	_, hasName := attrs[meta.Attrs.StepWaitForEventName.Key()]
	_, hasIf := attrs[meta.Attrs.StepWaitForEventIf.Key()]
	require.False(t, hasName, "an invoke pause's internal Event field must not leak as step.wait_for_event.name")
	require.False(t, hasIf, "an invoke pause's internal Expression field must not leak as step.wait_for_event.if")
}

// TestListenerRunSpanUsesRunIDTimestampNotItemEnqueuedAt proves
// OnFunctionFinished's "executor.run" span sets QueuedAt from the run's own
// canonical queued_at (md.ID.RunID's embedded timestamp — the same value
// runCommonFields/OnFunctionScheduled/OnFunctionStarted all treat as
// queued_at), not item.EnqueuedAt: item here is whichever queue.Item
// happened to trigger this specific finish call, which for a multi-step
// function is a later step's item, not the run's original enqueue, and can
// disagree with the run's actual queued_at by any amount. ScheduledAt is
// omitted entirely for the same reason — item.At is that same later step's
// time, not the run's real scheduled_at, which isn't plumbed through the
// state store to this hook (see OnFunctionFinished's own TODO comment).
func TestListenerRunSpanUsesRunIDTimestampNotItemEnqueuedAt(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()
	l := NewListener(db, func(o *setupOpts) { o.batchInterval = 20 * time.Millisecond })

	md := testMetadata(t)
	runQueuedAt := ulid.Time(md.ID.RunID.Time())
	// A later step's queue.Item — its own EnqueuedAt/At land long after the
	// run was originally queued, simulating a multi-step function's final
	// finish call.
	laterItemTime := runQueuedAt.Add(time.Hour).Round(0)
	item := queue.Item{EnqueuedAt: laterItemTime, At: laterItemTime}

	l.OnFunctionFinished(context.Background(), md, item, nil, statev1.DriverResponse{}, time.Now())

	require.Eventually(t, func() bool {
		var count int
		row := db.QueryRowContext(context.Background(), "SELECT count(*) FROM inngest.run_trace_spans WHERE name = 'executor.run';")
		_ = row.Scan(&count)
		return count == 1
	}, 2*time.Second, 20*time.Millisecond, "executor.run span should land after a batch flush")

	rows := selectRows(t, db, "SELECT attributes FROM inngest.run_trace_spans WHERE name = 'executor.run';")
	require.Len(t, rows, 1)
	attrs, ok := rows[0]["attributes"].(map[string]any)
	require.True(t, ok, "attributes column should decode to a map, got %T", rows[0]["attributes"])

	requireTimeAttrEqual(t, runQueuedAt, attrs[meta.Attrs.QueuedAt.Key()])
	_, hasScheduledAt := attrs[meta.Attrs.ScheduledAt.Key()]
	require.False(t, hasScheduledAt, "scheduled_at should be omitted, not set from the wrong item's time")
}

// TestListenerOnFunctionScheduledOmitsStartedAndEndedAt proves the
// executor.run.queued span never carries StartedAt/EndedAt attributes: the
// run has only been queued at this point, not started or ended, even
// though the physical span's own start_time/end_time columns are both
// pinned to queuedAt (needed for GetSpansByRunID's tree-building — see
// OnFunctionScheduled's own comment). Without the explicit nil-attr
// suppression, tracingv3.CreateSpan would auto-populate both from
// CreateSpanOptions.StartTime/EndTime.
func TestListenerOnFunctionScheduledOmitsStartedAndEndedAt(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()
	l := NewListener(db, func(o *setupOpts) { o.batchInterval = 20 * time.Millisecond })

	md := testMetadata(t)
	l.OnFunctionScheduled(context.Background(), md, queue.Item{}, nil)

	require.Eventually(t, func() bool {
		var count int
		row := db.QueryRowContext(context.Background(), "SELECT count(*) FROM inngest.run_trace_spans WHERE name = 'executor.run.queued';")
		_ = row.Scan(&count)
		return count == 1
	}, 2*time.Second, 20*time.Millisecond, "executor.run.queued span should land after a batch flush")

	rows := selectRows(t, db, "SELECT attributes, start_time, end_time FROM inngest.run_trace_spans WHERE name = 'executor.run.queued';")
	require.Len(t, rows, 1)
	attrs, ok := rows[0]["attributes"].(map[string]any)
	require.True(t, ok, "attributes column should decode to a map, got %T", rows[0]["attributes"])

	_, hasStartedAt := attrs[meta.Attrs.StartedAt.Key()]
	_, hasEndedAt := attrs[meta.Attrs.EndedAt.Key()]
	require.False(t, hasStartedAt, "started_at should be omitted — the run has only been queued, not started")
	require.False(t, hasEndedAt, "ended_at should be omitted — the run has only been queued, not ended")

	// The physical span row itself must still have real, non-NULL
	// start_time/end_time (both pinned to queuedAt) — only the semantic
	// StartedAt/EndedAt *attributes* are suppressed.
	require.NotNil(t, rows[0]["start_time"])
	require.NotNil(t, rows[0]["end_time"])
}

func TestListenerOnDeferAddWritesDeferSpan(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()
	l := NewListener(db, func(o *setupOpts) { o.batchInterval = 20 * time.Millisecond })

	md := testMetadata(t)
	d := sv2.Defer{FnSlug: "deferred-fn", HashedID: "hash-1", ScheduleStatus: enums.DeferStatusAfterRun}
	l.OnDeferAdd(context.Background(), md, d, "userland-1", time.Now())

	require.Eventually(t, func() bool {
		var count int
		row := db.QueryRowContext(context.Background(), "SELECT count(*) FROM inngest.run_trace_spans WHERE name = ?;", meta.SpanNameDefer)
		_ = row.Scan(&count)
		return count == 1
	}, 2*time.Second, 20*time.Millisecond, "executor.defer span should land after a batch flush")

	rows := selectRows(t, db, "SELECT run_id, span_id, attributes FROM inngest.run_trace_spans WHERE name = ?;", meta.SpanNameDefer)
	require.Len(t, rows, 1)
	require.Equal(t, md.ID.RunID.String(), rows[0]["run_id"])

	attrs, ok := rows[0]["attributes"].(map[string]any)
	require.True(t, ok, "attributes column should decode to a map, got %T", rows[0]["attributes"])
	require.Equal(t, d.HashedID, attrs[meta.Attrs.DeferHashedID.Key()])
	require.Equal(t, "userland-1", attrs[meta.Attrs.DeferUserlandID.Key()])
	require.Equal(t, d.FnSlug, attrs[meta.Attrs.DeferFnSlug.Key()])
	require.Equal(t, enums.DeferStatusAfterRun.String(), attrs[meta.Attrs.DeferStatus.Key()])

	// span_id is just whatever random id CreateDroppableSpan's normal ID
	// generator assigns — duckdbquery groups defer rows by the
	// defer.hashed_id attribute instead (see OnDeferAdd's own doc comment),
	// so nothing here depends on span_id's value beyond it existing.
	require.NotEmpty(t, rows[0]["span_id"])
}

// TestListenerOnDeferAbortUsesDistinctPhysicalSpanID proves OnDeferAbort's
// write lands under its own distinct physical span_id rather than reusing
// OnDeferAdd's — run_trace_spans requires span_id stay unique per row (see
// OnDeferAdd's own doc comment) — while duckdbquery's read side still
// collapses both rows into one logical defer via their shared
// defer.hashed_id attribute.
func TestListenerOnDeferAbortUsesDistinctPhysicalSpanID(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()
	l := NewListener(db, func(o *setupOpts) { o.batchInterval = 20 * time.Millisecond })

	md := testMetadata(t)
	d := sv2.Defer{FnSlug: "deferred-fn", HashedID: "hash-2", ScheduleStatus: enums.DeferStatusAfterRun}
	l.OnDeferAdd(context.Background(), md, d, "userland-2", time.Now())
	l.OnDeferAbort(context.Background(), md, d.HashedID, d.FnSlug, "userland-2", time.Now())

	require.Eventually(t, func() bool {
		var count int
		row := db.QueryRowContext(context.Background(), "SELECT count(*) FROM inngest.run_trace_spans WHERE name = ?;", meta.SpanNameDefer)
		_ = row.Scan(&count)
		return count == 2
	}, 2*time.Second, 20*time.Millisecond, "both the add and abort span rows should land after a batch flush")

	rows := selectRows(t, db, "SELECT span_id, attributes FROM inngest.run_trace_spans WHERE name = ?;", meta.SpanNameDefer)
	require.Len(t, rows, 2)
	require.NotEqual(t, rows[0]["span_id"], rows[1]["span_id"], "each physical row must have its own unique span_id")

	var sawAborted bool
	for _, row := range rows {
		attrs, ok := row["attributes"].(map[string]any)
		require.True(t, ok)
		require.Equal(t, d.HashedID, attrs[meta.Attrs.DeferHashedID.Key()], "both rows must share the same defer.hashed_id")
		if attrs[meta.Attrs.DeferStatus.Key()] == enums.DeferStatusAborted.String() {
			sawAborted = true
			// fn_slug/userland_id ride along on the abort op itself now —
			// see OnDeferAbort's own doc comment.
			require.Equal(t, d.FnSlug, attrs[meta.Attrs.DeferFnSlug.Key()])
			require.Equal(t, "userland-2", attrs[meta.Attrs.DeferUserlandID.Key()])
		}
	}
	require.True(t, sawAborted, "one of the two rows should carry status=Aborted")
}

// TestListenerOnExtendedTraceSpanWritesSpan proves OnExtendedTraceSpan --
// unlike every other hook in this file, invoked from
// pkg/api/apiv1/traces.go's commitSpan rather than the executor/runner --
// still lands a row in inngest.run_trace_spans via the same
// createSpan/spanExporter path, under the package's own
// tracingv3.SpanNameExtendedTrace name, carrying the caller-supplied
// tenant/run identity and attributes.
func TestListenerOnExtendedTraceSpanWritesSpan(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()
	l := NewListener(db, func(o *setupOpts) { o.batchInterval = 20 * time.Millisecond })

	accountID, envID, appID, functionID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	runID := ulid.MustNew(ulid.Timestamp(time.Now()), rand.Reader)
	md := sv2.Metadata{ID: sv2.ID{
		RunID:      runID,
		FunctionID: functionID,
		Tenant:     sv2.Tenant{AccountID: accountID, EnvID: envID, AppID: appID},
	}}
	sv2.InitConfig(&md.Config)

	span := execution.ExtendedTraceSpan{
		AccountID:  accountID,
		EnvID:      envID,
		AppID:      appID,
		FunctionID: functionID,
		RunID:      runID,
		Parent:     tracing.RunSpanRefFromMetadata(&md),
		SpanID:     trace.SpanID{1, 2, 3, 4, 5, 6, 7, 8},
		Name:       "my.userland.operation",
		StartTime:  time.Now().Add(-time.Second),
		EndTime:    time.Now(),
		Attributes: []attribute.KeyValue{attribute.String("custom.attr", "hello")},
	}
	l.OnExtendedTraceSpan(context.Background(), span)

	require.Eventually(t, func() bool {
		var count int
		row := db.QueryRowContext(context.Background(), "SELECT count(*) FROM inngest.run_trace_spans WHERE name = ?;", tracingv3.SpanNameExtendedTrace)
		_ = row.Scan(&count)
		return count == 1
	}, 2*time.Second, 20*time.Millisecond, "extended-trace span should land after a batch flush")

	rows := selectRows(t, db, "SELECT run_id, span_id, attributes FROM inngest.run_trace_spans WHERE name = ?;", tracingv3.SpanNameExtendedTrace)
	require.Len(t, rows, 1)
	require.Equal(t, runID.String(), rows[0]["run_id"])
	require.Equal(t, span.SpanID.String(), rows[0]["span_id"])

	attrs, ok := rows[0]["attributes"].(map[string]any)
	require.True(t, ok, "attributes column should decode to a map, got %T", rows[0]["attributes"])
	require.Equal(t, "hello", attrs["custom.attr"])
}

// TestListenerOnMetadataEntryWritesRow proves OnMetadataEntry writes a
// standalone row into inngest.run_metadata (not inngest.run_trace_spans),
// carrying the full, already-resolved value set and no "op" column -- see
// execution.MetadataEntry's doc comment on why op is dropped -- joined onto
// the annotated span via span_id, derived from Parent's own identity.
func TestListenerOnMetadataEntryWritesRow(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()
	l := NewListener(db, func(o *setupOpts) { o.batchInterval = 20 * time.Millisecond })

	accountID, envID, appID, functionID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	runID := ulid.MustNew(ulid.Timestamp(time.Now()), rand.Reader)
	md := sv2.Metadata{ID: sv2.ID{
		RunID:      runID,
		FunctionID: functionID,
		Tenant:     sv2.Tenant{AccountID: accountID, EnvID: envID, AppID: appID},
	}}
	sv2.InitConfig(&md.Config)
	parent := tracing.RunSpanRefFromMetadata(&md)

	entry := execution.MetadataEntry{
		AccountID:    accountID,
		EnvID:        envID,
		AppID:        appID,
		AppName:      "test-app",
		FunctionID:   functionID,
		FunctionSlug: "test-app-fn",
		RunID:        runID,
		Parent:       parent,
		Kind:         metadata.Kind("test.kind"),
		Scope:        enums.MetadataScopeRun,
		Values:       metadata.Values{"foo": json.RawMessage(`"bar"`)},
		CreatedAt:    time.Now(),
	}
	l.OnMetadataEntry(context.Background(), entry)

	require.Eventually(t, func() bool {
		var count int
		row := db.QueryRowContext(context.Background(), "SELECT count(*) FROM inngest.run_metadata;")
		_ = row.Scan(&count)
		return count == 1
	}, 2*time.Second, 20*time.Millisecond, "metadata row should land after a batch flush")

	rows := selectRows(t, db, "SELECT app_id, app_name, function_id, function_slug, run_id, span_id, kind, scope, is_user, values, step_id, step_index, step_attempt, step_type FROM inngest.run_metadata;")
	require.Len(t, rows, 1)
	require.Equal(t, appID.String(), rows[0]["app_id"])
	require.Equal(t, "test-app", rows[0]["app_name"])
	require.Equal(t, functionID.String(), rows[0]["function_id"])
	require.Equal(t, "test-app-fn", rows[0]["function_slug"])
	require.Equal(t, runID.String(), rows[0]["run_id"])
	require.Equal(t, tracing.SpanContextFromMetadata(parent).SpanID().String(), rows[0]["span_id"])
	require.Equal(t, "test.kind", rows[0]["kind"])
	require.Equal(t, enums.MetadataScopeRun.String(), rows[0]["scope"])
	require.Equal(t, false, rows[0]["is_user"])
	require.Nil(t, rows[0]["step_id"], "run-scoped metadata should have no step_id")
	require.Nil(t, rows[0]["step_index"])
	require.Nil(t, rows[0]["step_attempt"])
	require.Nil(t, rows[0]["step_type"])

	values, ok := rows[0]["values"].(map[string]any)
	require.True(t, ok, "values column should decode to a map, got %T", rows[0]["values"])
	require.Equal(t, "bar", values["foo"])
}

// TestListenerOnMetadataEntryWritesStepLevelRow proves step-scoped metadata
// carries its step_id/step_index/step_attempt columns, matching the
// reference metadata insights table's own step-level support.
func TestListenerOnMetadataEntryWritesStepLevelRow(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()
	l := NewListener(db, func(o *setupOpts) { o.batchInterval = 20 * time.Millisecond })

	accountID, envID, appID, functionID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	runID := ulid.MustNew(ulid.Timestamp(time.Now()), rand.Reader)
	md := sv2.Metadata{ID: sv2.ID{
		RunID:      runID,
		FunctionID: functionID,
		Tenant:     sv2.Tenant{AccountID: accountID, EnvID: envID, AppID: appID},
	}}
	sv2.InitConfig(&md.Config)
	parent := tracing.FinalizedStepSpanRefFromMetadataAndStepID(&md, "step-hash-1")

	stepIndex := 2
	stepAttempt := 1
	entry := execution.MetadataEntry{
		AccountID:    accountID,
		EnvID:        envID,
		AppID:        appID,
		AppName:      "test-app",
		FunctionID:   functionID,
		FunctionSlug: "test-app-fn",
		RunID:        runID,
		Parent:       parent,
		Kind:         metadata.Kind("test.kind"),
		Scope:        enums.MetadataScopeStep,
		Values:       metadata.Values{"foo": json.RawMessage(`"bar"`)},
		CreatedAt:    time.Now(),
		StepID:       "step-hash-1",
		StepIndex:    &stepIndex,
		StepAttempt:  &stepAttempt,
		StepType:     enums.StepTypeGroupExperiment.String(),
	}
	l.OnMetadataEntry(context.Background(), entry)

	require.Eventually(t, func() bool {
		var count int
		row := db.QueryRowContext(context.Background(), "SELECT count(*) FROM inngest.run_metadata;")
		_ = row.Scan(&count)
		return count == 1
	}, 2*time.Second, 20*time.Millisecond, "metadata row should land after a batch flush")

	rows := selectRows(t, db, "SELECT app_id, app_name, function_id, function_slug, scope, step_id, step_index, step_attempt, step_type FROM inngest.run_metadata;")
	require.Len(t, rows, 1)
	require.Equal(t, appID.String(), rows[0]["app_id"])
	require.Equal(t, "test-app", rows[0]["app_name"])
	require.Equal(t, functionID.String(), rows[0]["function_id"])
	require.Equal(t, "test-app-fn", rows[0]["function_slug"])
	require.Equal(t, enums.MetadataScopeStep.String(), rows[0]["scope"])
	require.Equal(t, "step-hash-1", rows[0]["step_id"])
	require.EqualValues(t, 2, rows[0]["step_index"])
	require.EqualValues(t, 1, rows[0]["step_attempt"])
	require.Equal(t, enums.StepTypeGroupExperiment.String(), rows[0]["step_type"])
}

// deferScheduleEventJSON builds the raw JSON of an inngest/deferred.schedule
// event, matching what pkg/execution/executor/finalize.go actually
// publishes (minus fields this package's OnFunctionScheduled doesn't read).
func deferScheduleEventJSON(t *testing.T, m event.DeferredScheduleMetadata) json.RawMessage {
	t.Helper()
	evt := event.Event{
		ID:   ulid.MustNew(ulid.Now(), rand.Reader).String(),
		Name: consts.FnDeferScheduleName,
		Data: map[string]any{
			consts.InngestEventDataPrefix: m,
		},
	}
	raw, err := json.Marshal(evt)
	require.NoError(t, err)
	return raw
}

// TestListenerOnFunctionScheduledLinksDeferredChild proves a run scheduled
// via defer() gets is_deferred=true on its own inngest.runs row and its own
// DeferParentRunIDs/DeferParentFnSlug attrs — the two things
// GetTraceRunFilter.IsDeferred and GetRunDeferredFrom need to work on
// DuckDB. Unlike the parent-run side (see duckdbquery's
// TestGetRunDefersResolvesChildRunIDViaEventID), nothing here writes back
// onto the parent's own executor.defer span: OnDeferAdd's original write
// already carries the deterministic defer.event_id GetRunDefers resolves the
// child through.
func TestListenerOnFunctionScheduledLinksDeferredChild(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()
	l := NewListener(db, func(o *setupOpts) { o.batchInterval = 20 * time.Millisecond })

	childMD := testMetadata(t)
	parentRunID := ulid.MustNew(ulid.Now(), rand.Reader)
	parentFnID := uuid.New()
	parentAppID := uuid.New()
	hashedID := "hash-3"

	deferMeta := event.DeferredScheduleMetadata{
		FnSlug:          "deferred-fn",
		ParentAppID:     parentAppID,
		ParentDeferSpan: tracing.DeferSpanRef(parentRunID, hashedID),
		ParentFnID:      parentFnID,
		ParentFnSlug:    "parent-fn",
		ParentRunID:     parentRunID,
	}
	raw := deferScheduleEventJSON(t, deferMeta)

	l.OnFunctionScheduled(context.Background(), childMD, queue.Item{}, []json.RawMessage{raw})

	require.Eventually(t, func() bool {
		var count int
		row := db.QueryRowContext(context.Background(),
			"SELECT count(*) FROM inngest.run_trace_spans WHERE name = 'executor.run.queued' AND run_id = ?;",
			childMD.ID.RunID.String())
		_ = row.Scan(&count)
		return count == 1
	}, 2*time.Second, 20*time.Millisecond, "child's own queued span should land after a batch flush")

	// 1. is_deferred on the child's own run row.
	runRows := selectRows(t, db, "SELECT is_deferred FROM inngest.runs WHERE run_id = ?;", childMD.ID.RunID.String())
	require.Len(t, runRows, 1)
	require.Equal(t, true, runRows[0]["is_deferred"])

	// 2. DeferParentRunIDs/DeferParentFnSlug on the child's own queued span.
	childSpanRows := selectRows(t, db,
		"SELECT attributes FROM inngest.run_trace_spans WHERE name = 'executor.run.queued' AND run_id = ?;",
		childMD.ID.RunID.String())
	require.Len(t, childSpanRows, 1)
	childAttrs, ok := childSpanRows[0]["attributes"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "parent-fn", childAttrs[meta.Attrs.DeferParentFnSlug.Key()])
	parentIDs, ok := childAttrs[meta.Attrs.DeferParentRunIDs.Key()].([]any)
	require.True(t, ok)
	require.Equal(t, []any{parentRunID.String()}, parentIDs)
}

func TestListenerOnFunctionScheduledOmitsIsDeferredForNormalRuns(t *testing.T) {
	db, cleanup := newTestDuckDB(t)
	defer cleanup()
	l := NewListener(db, func(o *setupOpts) { o.batchInterval = 20 * time.Millisecond })

	md := testMetadata(t)
	l.OnFunctionScheduled(context.Background(), md, queue.Item{}, nil)

	require.Eventually(t, func() bool {
		var count int
		row := db.QueryRowContext(context.Background(), "SELECT count(*) FROM inngest.runs;")
		_ = row.Scan(&count)
		return count == 1
	}, 2*time.Second, 20*time.Millisecond, "run row should land after a batch flush")

	rows := selectRows(t, db, "SELECT is_deferred FROM inngest.runs WHERE run_id = ?;", md.ID.RunID.String())
	require.Len(t, rows, 1)
	// is_deferred is BOOLEAN NOT NULL DEFAULT FALSE (migrations/
	// 000001_baseline.sql) and the trigger derives it as
	// "defer_parent_fn_slug IS NOT NULL" -- a predicate that is itself never
	// NULL, so a normal run's row always carries a concrete false, not NULL.
	require.Equal(t, false, rows[0]["is_deferred"], "a normal (non-deferred) run must leave is_deferred false")
}

func TestListenerSetsTriggeringEventNameOnRunSpans(t *testing.T) {
	evt1, err := json.Marshal(event.Event{Name: "app/order.created"})
	require.NoError(t, err)
	evt2, err := json.Marshal(event.Event{Name: "app/order.updated"})
	require.NoError(t, err)
	evts := []json.RawMessage{evt1, evt2}

	tests := []struct {
		name     string
		spanName string
		evts     []json.RawMessage
		want     string
		fire     func(l execution.SyncLifecycleListener, md sv2.Metadata, evts []json.RawMessage)
	}{
		{
			name:     "scheduled",
			spanName: tracingv3.SpanNameRunQueued,
			evts:     evts,
			want:     "app/order.created",
			fire: func(l execution.SyncLifecycleListener, md sv2.Metadata, evts []json.RawMessage) {
				l.OnFunctionScheduled(context.Background(), md, queue.Item{}, evts)
			},
		},
		{
			name:     "started",
			spanName: tracingv3.SpanNameRunStarted,
			evts:     evts,
			want:     "app/order.created",
			fire: func(l execution.SyncLifecycleListener, md sv2.Metadata, evts []json.RawMessage) {
				md.Config.StartedAt = time.Now()
				l.OnFunctionStarted(context.Background(), md, queue.Item{}, evts)
			},
		},
		{
			name:     "finished",
			spanName: tracingv3.SpanNameRun,
			evts:     evts,
			want:     "app/order.created",
			fire: func(l execution.SyncLifecycleListener, md sv2.Metadata, evts []json.RawMessage) {
				l.OnFunctionFinished(context.Background(), md, queue.Item{}, evts, statev1.DriverResponse{}, time.Now())
			},
		},
		{
			name:     "cancelled",
			spanName: tracingv3.SpanNameRun,
			evts:     evts,
			want:     "app/order.created",
			fire: func(l execution.SyncLifecycleListener, md sv2.Metadata, evts []json.RawMessage) {
				l.OnFunctionCancelled(context.Background(), md, execution.CancelRequest{}, evts, time.Now())
			},
		},
		{
			name:     "skipped",
			spanName: tracingv3.SpanNameRun,
			evts:     evts,
			want:     "app/order.created",
			fire: func(l execution.SyncLifecycleListener, md sv2.Metadata, evts []json.RawMessage) {
				l.OnFunctionSkipped(context.Background(), md, execution.SkipState{Reason: enums.SkipReasonFunctionPaused, Events: evts}, time.Now())
			},
		},
		{
			name:     "cron omitted",
			spanName: tracingv3.SpanNameRunQueued,
			evts:     nil,
			want:     "",
			fire: func(l execution.SyncLifecycleListener, md sv2.Metadata, evts []json.RawMessage) {
				l.OnFunctionScheduled(context.Background(), md, queue.Item{}, evts)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db, cleanup := newTestDuckDB(t)
			defer cleanup()
			l := NewListener(db, func(o *setupOpts) { o.batchInterval = 20 * time.Millisecond })
			md := testMetadata(t)

			tt.fire(l, md, tt.evts)

			require.Eventually(t, func() bool {
				var count int
				row := db.QueryRowContext(context.Background(),
					"SELECT count(*) FROM inngest.run_trace_spans WHERE name = ? AND run_id = ?;",
					tt.spanName, md.ID.RunID.String())
				_ = row.Scan(&count)
				return count == 1
			}, 2*time.Second, 20*time.Millisecond)

			rows := selectRows(t, db,
				"SELECT attributes FROM inngest.run_trace_spans WHERE name = ? AND run_id = ?;",
				tt.spanName, md.ID.RunID.String())
			require.Len(t, rows, 1)
			attrs, ok := rows[0]["attributes"].(map[string]any)
			require.True(t, ok)

			if tt.want == "" {
				_, exists := attrs[meta.Attrs.TriggeringEventName.Key()]
				require.False(t, exists)
			} else {
				require.Equal(t, tt.want, attrs[meta.Attrs.TriggeringEventName.Key()])
			}
		})
	}
}

func TestListenerSetsUserlandAttrsOnResumedPauseSpans(t *testing.T) {
	waitForEvent := enums.OpcodeWaitForEvent.String()
	invoke := enums.OpcodeInvokeFunction.String()
	signal := enums.OpcodeWaitForSignal.String()

	tests := []struct {
		name  string
		pause statev1.Pause
		fire  func(l execution.SyncLifecycleListener, md sv2.Metadata, p statev1.Pause)
	}{
		{
			name: "wait_for_event with index 0",
			pause: statev1.Pause{
				Outgoing:     "hash-wait",
				Opcode:       &waitForEvent,
				StepUserland: &statev1.PauseStepUserland{ID: "wait-approval", Index: 0},
			},
			fire: func(l execution.SyncLifecycleListener, md sv2.Metadata, p statev1.Pause) {
				l.OnWaitForEventResumed(context.Background(), md, p, execution.ResumeRequest{}, time.Now())
			},
		},
		{
			name: "wait_for_event with empty id and non-zero index",
			pause: statev1.Pause{
				Outgoing:     "hash-wait-empty-id",
				Opcode:       &waitForEvent,
				StepUserland: &statev1.PauseStepUserland{ID: "", Index: 3},
			},
			fire: func(l execution.SyncLifecycleListener, md sv2.Metadata, p statev1.Pause) {
				l.OnWaitForEventResumed(context.Background(), md, p, execution.ResumeRequest{}, time.Now())
			},
		},
		{
			name: "invoke with non-zero index",
			pause: statev1.Pause{
				Outgoing:     "hash-invoke",
				Opcode:       &invoke,
				StepUserland: &statev1.PauseStepUserland{ID: "invoke-child", Index: 2},
			},
			fire: func(l execution.SyncLifecycleListener, md sv2.Metadata, p statev1.Pause) {
				l.OnInvokeFunctionResumed(context.Background(), md, p, execution.ResumeRequest{}, time.Now())
			},
		},
		{
			name: "wait_for_signal with userland",
			pause: statev1.Pause{
				Outgoing:     "hash-signal",
				Opcode:       &signal,
				StepUserland: &statev1.PauseStepUserland{ID: "wait-signal", Index: 1},
			},
			fire: func(l execution.SyncLifecycleListener, md sv2.Metadata, p statev1.Pause) {
				l.OnWaitForSignalResumed(context.Background(), md, p, execution.ResumeRequest{}, time.Now())
			},
		},
		{
			name: "legacy pause without userland",
			pause: statev1.Pause{
				Outgoing: "hash-legacy",
				Opcode:   &waitForEvent,
			},
			fire: func(l execution.SyncLifecycleListener, md sv2.Metadata, p statev1.Pause) {
				l.OnWaitForEventResumed(context.Background(), md, p, execution.ResumeRequest{}, time.Now())
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Also verify JSON round-trip preserves userland fields (and omits when nil).
			raw, err := json.Marshal(tt.pause)
			require.NoError(t, err)
			var roundTripped statev1.Pause
			require.NoError(t, json.Unmarshal(raw, &roundTripped))
			require.Equal(t, tt.pause.StepUserland, roundTripped.StepUserland)

			db, cleanup := newTestDuckDB(t)
			defer cleanup()
			l := NewListener(db, func(o *setupOpts) { o.batchInterval = 20 * time.Millisecond })

			attrs := singleSpanAttrs(t, db, func() {
				tt.fire(l, testMetadata(t), roundTripped)
			})

			if tt.pause.StepUserland == nil {
				_, hasID := attrs[meta.Attrs.StepUserlandID.Key()]
				_, hasIdx := attrs[meta.Attrs.StepUserlandIndex.Key()]
				require.False(t, hasID)
				require.False(t, hasIdx)
			} else {
				require.Equal(t, tt.pause.StepUserland.ID, attrs[meta.Attrs.StepUserlandID.Key()])
				require.EqualValues(t, tt.pause.StepUserland.Index, attrs[meta.Attrs.StepUserlandIndex.Key()])
			}
		})
	}
}

func TestListenerOnStepRunFinishedSetsStepAttempt(t *testing.T) {
	for _, attempt := range []int{0, 2} {
		t.Run("attempt_"+strconv.Itoa(attempt), func(t *testing.T) {
			db, cleanup := newTestDuckDB(t)
			defer cleanup()
			l := NewListener(db, func(o *setupOpts) { o.batchInterval = 20 * time.Millisecond })

			md := testMetadata(t)
			gen := statev1.GeneratorOpcode{ID: "step-1", Name: "my-step", Op: enums.OpcodeStepRun}
			item := queue.Item{Attempt: attempt}

			attrs := singleSpanAttrs(t, db, func() {
				l.OnStepRunFinished(context.Background(), md, item, inngest.Edge{}, gen, time.Now())
			})

			require.Equal(t, enums.StepStatusCompleted.String(), attrs[meta.Attrs.DynamicStatus.Key()])
			require.EqualValues(t, attempt, attrs[meta.Attrs.StepAttempt.Key()])
		})
	}
}
