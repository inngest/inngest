package e2etest

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/clickhouse/dashboards"
	"github.com/inngest/inngest/pkg/clickhouse/driver"
	"github.com/inngest/inngest/pkg/clickhouse/insights"
	chquery "github.com/inngest/inngest/pkg/clickhouse/query"
	chtracing "github.com/inngest/inngest/pkg/clickhouse/tracing"
	"github.com/inngest/inngest/pkg/cqrs"
	dbclickhouse "github.com/inngest/inngest/pkg/db/clickhouse"
	"github.com/inngest/inngest/pkg/enums"
	tracingv3 "github.com/inngest/inngest/pkg/tracing/v3"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func requireLocalClickHouse(t *testing.T) string {
	t.Helper()
	bin, err := exec.LookPath("clickhouse")
	if err != nil {
		t.Skip("local clickhouse binary not found in PATH")
	}
	return bin
}

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return b
}

func msStr(t time.Time) string {
	return strconv.FormatInt(t.UnixMilli(), 10)
}

func makeULIDAt(ts time.Time, entropyByte byte) ulid.ULID {
	var id ulid.ULID
	_ = id.SetTime(ulid.Timestamp(ts))
	_ = id.SetEntropy([]byte{
		entropyByte, entropyByte, entropyByte, entropyByte, entropyByte,
		entropyByte, entropyByte, entropyByte, entropyByte, entropyByte,
	})
	return id
}

func TestClickHouseEndToEnd(t *testing.T) {
	binPath := requireLocalClickHouse(t)
	ctx := context.Background()

	// -------------------------------------------------------------------------
	// 0. Start managed ClickHouse subprocess & apply migrations
	// -------------------------------------------------------------------------
	openStart := time.Now()
	h, err := driver.Open(ctx, driver.Options{
		Mode:       driver.ModeSubprocess,
		BinaryPath: binPath,
		Persist:    false,
	})
	require.NoError(t, err, "driver.Open(ModeSubprocess)")
	coldStartDur := time.Since(openStart)
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = h.Close(closeCtx)
	})
	t.Logf("[perf] clickhouse cold-start: %s (tcp=%s, http=%s, binary=%s)", coldStartDur, h.TCPAddr, h.HTTPAddr, binPath)

	migStart := time.Now()
	require.NoError(t, dbclickhouse.Migrate(ctx, h, dbclickhouse.MigrateOptions{}), "dbclickhouse.Migrate")
	migDur := time.Since(migStart)
	t.Logf("[perf] clickhouse migrate + grants: %s", migDur)

	// Log server version for reference.
	var chVersion string
	require.NoError(t, h.Read.QueryRow(ctx, "SELECT version()").Scan(&chVersion))
	t.Logf("[info] live clickhouse version: %s", chVersion)

	// Shared identifiers and deterministic timestamps within the current hour.
	baseTime := time.Now().UTC().Truncate(time.Millisecond).Add(-2 * time.Minute)
	accountID := uuid.New()
	envID := uuid.New()
	appID := uuid.New()
	fnAID := uuid.New()
	fnBID := uuid.New()
	const (
		appName  = "billing-app"
		fnASlug  = "billing-app-charge-order"
		fnBSlug  = "billing-app-sync-ledger"
		stepName = "Charge card"
		stepID   = "charge-card"
		stepHash = "step-hash-charge-card"
	)

	runAQueuedAt := baseTime
	runAStartedAt := baseTime.Add(100 * time.Millisecond)
	runAEndedAt := baseTime.Add(2500 * time.Millisecond)
	runAID := makeULIDAt(runAQueuedAt, 0x11)
	evtAID := makeULIDAt(runAQueuedAt.Add(-50*time.Millisecond), 0x21)

	runBQueuedAt := baseTime.Add(5 * time.Second)
	runBStartedAt := runBQueuedAt.Add(150 * time.Millisecond)
	runBID := makeULIDAt(runBQueuedAt, 0x12)
	evtBID := makeULIDAt(runBQueuedAt.Add(-50*time.Millisecond), 0x22)

	inserter := chtracing.NewClickHouseInserter(h.Write)

	// -------------------------------------------------------------------------
	// 1. Write Path + MVs + Conditional TTL on open_runs
	// -------------------------------------------------------------------------
	t.Run("1_WritePath_MVs_And_OpenRunsConditionalTTL", func(t *testing.T) {
		runAEventInput := mustJSON(t, []map[string]any{
			{
				"id":   "evt-order-100",
				"name": "order/created",
				"ts":   runAQueuedAt.UnixMilli(),
				"v":    "2026-01-01",
				"data": map[string]any{
					"key":    "hello-order",
					"amount": 150,
					"tier":   "pro",
					"paid":   true,
				},
			},
		})
		runBEventInput := mustJSON(t, []map[string]any{
			{
				"id":   "evt-ledger-200",
				"name": "ledger/sync",
				"ts":   runBQueuedAt.UnixMilli(),
				"v":    "2026-01-01",
				"data": map[string]any{
					"key":    "hello-ledger",
					"amount": 25,
					"tier":   "free",
					"paid":   false,
				},
			},
		})

		runASessions := []map[string]string{
			{"key": "user", "id": "user-alpha"},
			{"key": "org", "id": "org-1"},
		}
		runBSessions := []map[string]string{
			{"key": "user", "id": "user-alpha"},
		}

		spans := []tracingv3.Span{
			// Run A (closed): queued -> started -> pause_started -> step attempt 0 -> step attempt 1 -> extended_trace -> executor.run
			{
				AccountID:    accountID,
				EnvID:        envID,
				AppID:        appID,
				AppName:      appName,
				FunctionID:   fnAID,
				FunctionSlug: fnASlug,
				RunID:        runAID,
				RunQueuedAt:  runAQueuedAt,
				TraceID:      "trace-run-a",
				SpanID:       "span-a-queued",
				Name:         tracingv3.SpanNameRunQueued,
				StartTime:    runAQueuedAt,
				EndTime:      runAQueuedAt,
				Attributes: mustJSON(t, map[string]any{
					"_inngest.scheduled_at":       msStr(runAQueuedAt),
					"_inngest.dynamic.status":     "Queued",
					"_inngest.event.trigger.name": "order/created",
					"_inngest.event.ids":          []string{evtAID.String()},
					"_inngest.event.sessions":     runASessions,
				}),
				Input: runAEventInput,
			},
			{
				AccountID:    accountID,
				EnvID:        envID,
				AppID:        appID,
				AppName:      appName,
				FunctionID:   fnAID,
				FunctionSlug: fnASlug,
				RunID:        runAID,
				RunQueuedAt:  runAQueuedAt,
				TraceID:      "trace-run-a",
				SpanID:       "span-a-started",
				ParentSpanID: "span-a-queued",
				Name:         tracingv3.SpanNameRunStarted,
				StartTime:    runAStartedAt,
				EndTime:      runAStartedAt,
				Attributes: mustJSON(t, map[string]any{
					"_inngest.scheduled_at":       msStr(runAQueuedAt),
					"_inngest.started_at":         msStr(runAStartedAt),
					"_inngest.dynamic.status":     "Running",
					"_inngest.event.trigger.name": "order/created",
					"_inngest.event.ids":          []string{evtAID.String()},
					"_inngest.event.sessions":     runASessions,
				}),
				Input: runAEventInput,
			},
			{
				AccountID:    accountID,
				EnvID:        envID,
				AppID:        appID,
				AppName:      appName,
				FunctionID:   fnAID,
				FunctionSlug: fnASlug,
				RunID:        runAID,
				RunQueuedAt:  runAQueuedAt,
				TraceID:      "trace-run-a",
				SpanID:       "span-a-step-pause",
				ParentSpanID: "span-a-root",
				Name:         tracingv3.SpanNameStepPauseStarted,
				StartTime:    runAStartedAt.Add(100 * time.Millisecond),
				EndTime:      runAStartedAt.Add(100 * time.Millisecond),
				Attributes: mustJSON(t, map[string]any{
					"_inngest.queued_at":           msStr(runAStartedAt.Add(100 * time.Millisecond)),
					"_inngest.started_at":          msStr(runAStartedAt.Add(100 * time.Millisecond)),
					"_inngest.step.name":           stepName,
					"_inngest.step.type":           "StepRun",
					"_inngest.step.id":             stepHash,
					"_inngest.step.userland.id":    stepID,
					"_inngest.step.userland.index": 0,
					"_inngest.step.attempt":        0,
					"_inngest.dynamic.status":      "Waiting",
				}),
			},
			{
				AccountID:    accountID,
				EnvID:        envID,
				AppID:        appID,
				AppName:      appName,
				FunctionID:   fnAID,
				FunctionSlug: fnASlug,
				RunID:        runAID,
				RunQueuedAt:  runAQueuedAt,
				TraceID:      "trace-run-a",
				SpanID:       "span-a-step-att0",
				ParentSpanID: "span-a-root",
				Name:         tracingv3.SpanNameStep,
				StartTime:    runAStartedAt.Add(100 * time.Millisecond),
				EndTime:      runAStartedAt.Add(500 * time.Millisecond),
				Attributes: mustJSON(t, map[string]any{
					"_inngest.queued_at":           msStr(runAStartedAt.Add(100 * time.Millisecond)),
					"_inngest.started_at":          msStr(runAStartedAt.Add(150 * time.Millisecond)),
					"_inngest.ended_at":            msStr(runAStartedAt.Add(500 * time.Millisecond)),
					"_inngest.step.name":           stepName,
					"_inngest.step.type":           "StepRun",
					"_inngest.step.id":             stepHash,
					"_inngest.step.userland.id":    stepID,
					"_inngest.step.userland.index": 0,
					"_inngest.step.attempt":        0,
					"_inngest.dynamic.status":      "Errored",
				}),
				Error: mustJSON(t, map[string]any{"message": "gateway timeout", "retryable": true}),
			},
			{
				AccountID:    accountID,
				EnvID:        envID,
				AppID:        appID,
				AppName:      appName,
				FunctionID:   fnAID,
				FunctionSlug: fnASlug,
				RunID:        runAID,
				RunQueuedAt:  runAQueuedAt,
				TraceID:      "trace-run-a",
				SpanID:       "span-a-step-att1",
				ParentSpanID: "span-a-root",
				Name:         tracingv3.SpanNameStep,
				StartTime:    runAStartedAt.Add(800 * time.Millisecond),
				EndTime:      runAStartedAt.Add(1600 * time.Millisecond),
				Attributes: mustJSON(t, map[string]any{
					"_inngest.queued_at":           msStr(runAStartedAt.Add(750 * time.Millisecond)),
					"_inngest.started_at":          msStr(runAStartedAt.Add(800 * time.Millisecond)),
					"_inngest.ended_at":            msStr(runAStartedAt.Add(1600 * time.Millisecond)),
					"_inngest.step.name":           stepName,
					"_inngest.step.type":           "StepRun",
					"_inngest.step.id":             stepHash,
					"_inngest.step.userland.id":    stepID,
					"_inngest.step.userland.index": 0,
					"_inngest.step.attempt":        1,
					"_inngest.dynamic.status":      "Completed",
				}),
				Output: mustJSON(t, map[string]any{"charged": true, "receipt_id": "rcpt-999"}),
			},
			{
				AccountID:    accountID,
				EnvID:        envID,
				AppID:        appID,
				AppName:      appName,
				FunctionID:   fnAID,
				FunctionSlug: fnASlug,
				RunID:        runAID,
				RunQueuedAt:  runAQueuedAt,
				TraceID:      "trace-run-a",
				SpanID:       "span-a-ext-1",
				ParentSpanID: "span-a-step-att1",
				Name:         tracingv3.SpanNameExtendedTrace,
				StartTime:    runAStartedAt.Add(900 * time.Millisecond),
				EndTime:      runAStartedAt.Add(1400 * time.Millisecond),
				Attributes: mustJSON(t, map[string]any{
					"_inngest.step.id":                stepHash,
					"_inngest.step.userland.id":       stepID,
					"_inngest.step.userland.index":    0,
					"_inngest.step.attempt":           1,
					"_inngest.userland.name":          "stripe.charges.create",
					"_inngest.userland.kind":          "CLIENT",
					"_inngest.userland.scope.name":    "billing.stripe",
					"_inngest.userland.scope.version": "1.2.3",
					"_inngest.userland.service.name":  "billing-worker",
					"http.response.status_code":       "200",
				}),
			},
			{
				AccountID:    accountID,
				EnvID:        envID,
				AppID:        appID,
				AppName:      appName,
				FunctionID:   fnAID,
				FunctionSlug: fnASlug,
				RunID:        runAID,
				RunQueuedAt:  runAQueuedAt,
				TraceID:      "trace-run-a",
				SpanID:       "span-a-root",
				Name:         tracingv3.SpanNameRun,
				StartTime:    runAStartedAt,
				EndTime:      runAEndedAt,
				Attributes: mustJSON(t, map[string]any{
					"_inngest.scheduled_at":       msStr(runAQueuedAt),
					"_inngest.started_at":         msStr(runAStartedAt),
					"_inngest.ended_at":           msStr(runAEndedAt),
					"_inngest.dynamic.status":     "Completed",
					"_inngest.event.trigger.name": "order/created",
					"_inngest.event.ids":          []string{evtAID.String()},
					"_inngest.event.sessions":     runASessions,
				}),
				Input:  runAEventInput,
				Output: mustJSON(t, map[string]any{"ok": true, "order_id": "ord-100", "total": 150}),
			},

			// Run B (in-flight / open): queued -> started (no executor.run yet)
			{
				AccountID:    accountID,
				EnvID:        envID,
				AppID:        appID,
				AppName:      appName,
				FunctionID:   fnBID,
				FunctionSlug: fnBSlug,
				RunID:        runBID,
				RunQueuedAt:  runBQueuedAt,
				TraceID:      "trace-run-b",
				SpanID:       "span-b-queued",
				Name:         tracingv3.SpanNameRunQueued,
				StartTime:    runBQueuedAt,
				EndTime:      runBQueuedAt,
				Attributes: mustJSON(t, map[string]any{
					"_inngest.scheduled_at":       msStr(runBQueuedAt),
					"_inngest.dynamic.status":     "Queued",
					"_inngest.event.trigger.name": "ledger/sync",
					"_inngest.event.ids":          []string{evtBID.String()},
					"_inngest.event.sessions":     runBSessions,
				}),
				Input: runBEventInput,
			},
			{
				AccountID:    accountID,
				EnvID:        envID,
				AppID:        appID,
				AppName:      appName,
				FunctionID:   fnBID,
				FunctionSlug: fnBSlug,
				RunID:        runBID,
				RunQueuedAt:  runBQueuedAt,
				TraceID:      "trace-run-b",
				SpanID:       "span-b-started",
				ParentSpanID: "span-b-queued",
				Name:         tracingv3.SpanNameRunStarted,
				StartTime:    runBStartedAt,
				EndTime:      runBStartedAt,
				Attributes: mustJSON(t, map[string]any{
					"_inngest.scheduled_at":       msStr(runBQueuedAt),
					"_inngest.started_at":         msStr(runBStartedAt),
					"_inngest.dynamic.status":     "Running",
					"_inngest.event.trigger.name": "ledger/sync",
					"_inngest.event.ids":          []string{evtBID.String()},
					"_inngest.event.sessions":     runBSessions,
				}),
				Input: runBEventInput,
			},
		}

		insSpansStart := time.Now()
		require.NoError(t, inserter.InsertSpans(ctx, spans), "InsertSpans")
		t.Logf("[perf] InsertSpans (%d spans): %s", len(spans), time.Since(insSpansStart))

		// Insert run-level and step-level metadata (both is_user=true and is_user=false).
		sID := stepID
		sIdx := 0
		sAtt := 1
		sType := "StepRun"
		metaEntries := []tracingv3.RunMetadata{
			{
				AccountID:    accountID,
				EnvID:        envID,
				AppID:        appID,
				AppName:      appName,
				FunctionID:   fnAID,
				FunctionSlug: fnASlug,
				RunID:        runAID,
				RunQueuedAt:  runAQueuedAt,
				SpanID:       "span-a-root",
				Scope:        "run",
				Kind:         "userland.default",
				IsUser:       true,
				Values:       mustJSON(t, map[string]any{"customer_tier": "pro", "note": nil}),
				CreatedAt:    runAStartedAt.Add(50 * time.Millisecond),
			},
			{
				AccountID:    accountID,
				EnvID:        envID,
				AppID:        appID,
				AppName:      appName,
				FunctionID:   fnAID,
				FunctionSlug: fnASlug,
				RunID:        runAID,
				RunQueuedAt:  runAQueuedAt,
				SpanID:       "span-a-root",
				Scope:        "run",
				Kind:         "inngest.ai",
				IsUser:       false,
				Values:       mustJSON(t, map[string]any{"model": "gpt-4o", "tokens": 420}),
				CreatedAt:    runAStartedAt.Add(60 * time.Millisecond),
			},
			{
				AccountID:    accountID,
				EnvID:        envID,
				AppID:        appID,
				AppName:      appName,
				FunctionID:   fnAID,
				FunctionSlug: fnASlug,
				RunID:        runAID,
				RunQueuedAt:  runAQueuedAt,
				SpanID:       "span-a-step-att1",
				Scope:        "step",
				Kind:         "userland.payment",
				IsUser:       true,
				Values:       mustJSON(t, map[string]any{"provider": "stripe", "latency_ms": 180}),
				CreatedAt:    runAStartedAt.Add(1500 * time.Millisecond),
				StepID:       &sID,
				StepIndex:    &sIdx,
				StepAttempt:  &sAtt,
				StepType:     &sType,
			},
			{
				AccountID:    accountID,
				EnvID:        envID,
				AppID:        appID,
				AppName:      appName,
				FunctionID:   fnAID,
				FunctionSlug: fnASlug,
				RunID:        runAID,
				RunQueuedAt:  runAQueuedAt,
				SpanID:       "span-a-step-att1",
				Scope:        "step",
				Kind:         "inngest.http",
				IsUser:       false,
				Values:       mustJSON(t, map[string]any{"status_code": 200}),
				CreatedAt:    runAStartedAt.Add(1550 * time.Millisecond),
				StepID:       &sID,
				StepIndex:    &sIdx,
				StepAttempt:  &sAtt,
				StepType:     &sType,
			},
		}

		insMetaStart := time.Now()
		require.NoError(t, inserter.InsertRunMetadata(ctx, metaEntries), "InsertRunMetadata")
		t.Logf("[perf] InsertRunMetadata (%d entries): %s", len(metaEntries), time.Since(insMetaStart))

		// Insert events.
		srcID := "key-prod"
		events := []tracingv3.Event{
			{
				AccountID:  accountID,
				EnvID:      envID,
				InternalID: evtAID,
				ReceivedAt: runAQueuedAt.Add(-50 * time.Millisecond),
				Source:     "api",
				SourceID:   &srcID,
				EventID:    "evt-order-100",
				EventName:  "order/created",
				EventTS:    runAQueuedAt.Add(-60 * time.Millisecond),
				EventData:  mustJSON(t, map[string]any{"key": "hello-order", "amount": 150, "tier": "pro"}),
				EventMeta:  mustJSON(t, map[string]any{"source": "checkout"}),
				EventV:     "2026-01-01",
			},
			{
				AccountID:  accountID,
				EnvID:      envID,
				InternalID: evtBID,
				ReceivedAt: runBQueuedAt.Add(-50 * time.Millisecond),
				Source:     "api",
				EventID:    "evt-ledger-200",
				EventName:  "ledger/sync",
				EventTS:    runBQueuedAt.Add(-60 * time.Millisecond),
				EventData:  mustJSON(t, map[string]any{"key": "hello-ledger", "amount": 25, "tier": "free"}),
				EventMeta:  mustJSON(t, map[string]any{"source": "cron"}),
				EventV:     "2026-01-01",
			},
		}

		insEvStart := time.Now()
		require.NoError(t, inserter.InsertEvents(ctx, events), "InsertEvents")
		t.Logf("[perf] InsertEvents (%d events): %s", len(events), time.Since(insEvStart))

		// Assert MVs populated:
		// 1. runs (1 row: Run A)
		var runsCount uint64
		require.NoError(t, h.Read.QueryRow(ctx, "SELECT count() FROM runs").Scan(&runsCount))
		require.Equal(t, uint64(1), runsCount, "runs should contain exactly Run A")

		var gotRunID, gotStatus, gotApp, gotSlug string
		var gotSessKeys, gotSessIDs, gotEventIDs []string
		require.NoError(t, h.Read.QueryRow(ctx,
			"SELECT run_id, status, app_name, function_slug, sessions.key, sessions.id, event_ids FROM runs",
		).Scan(&gotRunID, &gotStatus, &gotApp, &gotSlug, &gotSessKeys, &gotSessIDs, &gotEventIDs))
		require.Equal(t, runAID.String(), gotRunID)
		require.Equal(t, "Completed", gotStatus)
		require.Equal(t, appName, gotApp)
		require.Equal(t, fnASlug, gotSlug)
		require.Equal(t, []string{"user", "org"}, gotSessKeys)
		require.Equal(t, []string{"user-alpha", "org-1"}, gotSessIDs)
		require.Equal(t, []string{evtAID.String()}, gotEventIDs)

		// 2. open_runs FINAL (Run A has ended_at IS NOT NULL, Run B has ended_at IS NULL)
		openRows, err := h.Read.Query(ctx, "SELECT run_id, status, ended_at FROM open_runs FINAL ORDER BY run_id")
		require.NoError(t, err)
		type openRunRow struct {
			runID   string
			status  string
			endedAt *time.Time
		}
		var openGot []openRunRow
		for openRows.Next() {
			var r openRunRow
			require.NoError(t, openRows.Scan(&r.runID, &r.status, &r.endedAt))
			openGot = append(openGot, r)
		}
		require.NoError(t, openRows.Err())
		require.NoError(t, openRows.Close())
		require.Len(t, openGot, 2, "open_runs FINAL should have Run A (ended) and Run B (open)")
		require.Equal(t, runAID.String(), openGot[0].runID)
		require.NotNil(t, openGot[0].endedAt, "Run A in open_runs FINAL must have ended_at IS NOT NULL")
		require.Equal(t, "Completed", openGot[0].status)
		require.Equal(t, runBID.String(), openGot[1].runID)
		require.Nil(t, openGot[1].endedAt, "Run B in open_runs FINAL must have ended_at IS NULL")
		require.Equal(t, "Running", openGot[1].status)

		// 3. run_step_attempts (plain MergeTree: 2 executor.step attempts; pause_started excluded)
		attRows, err := h.Read.Query(ctx, "SELECT id, attempt, status, ended_at FROM run_step_attempts ORDER BY attempt")
		require.NoError(t, err)
		type attRow struct {
			id      string
			attempt uint8
			status  string
			endedAt *time.Time
		}
		var atts []attRow
		for attRows.Next() {
			var r attRow
			require.NoError(t, attRows.Scan(&r.id, &r.attempt, &r.status, &r.endedAt))
			atts = append(atts, r)
		}
		require.NoError(t, attRows.Err())
		require.NoError(t, attRows.Close())
		require.Len(t, atts, 2, "run_step_attempts should hold finalized executor.step attempts 0 and 1")
		require.Equal(t, stepID, atts[0].id)
		require.Equal(t, uint8(0), atts[0].attempt)
		require.Equal(t, "Errored", atts[0].status)
		require.NotNil(t, atts[0].endedAt)
		require.Equal(t, stepID, atts[1].id)
		require.Equal(t, uint8(1), atts[1].attempt)
		require.Equal(t, "Completed", atts[1].status)
		require.NotNil(t, atts[1].endedAt)

		// 4. run_extended_trace_spans (plain MergeTree: 1 row)
		var extCount uint64
		require.NoError(t, h.Read.QueryRow(ctx, "SELECT count() FROM run_extended_trace_spans").Scan(&extCount))
		require.Equal(t, uint64(1), extCount)
		var extName, extScope, extSvc string
		require.NoError(t, h.Read.QueryRow(ctx, "SELECT name, scope_name, service_name FROM run_extended_trace_spans").Scan(&extName, &extScope, &extSvc))
		require.Equal(t, "stripe.charges.create", extName)
		require.Equal(t, "billing.stripe", extScope)
		require.Equal(t, "billing-worker", extSvc)

		// 5. event_runs_lookup (plain MergeTree: 2 rows: evtA -> Run A, evtB -> Run B)
		var lookupCount uint64
		require.NoError(t, h.Read.QueryRow(ctx, "SELECT count() FROM event_runs_lookup").Scan(&lookupCount))
		require.Equal(t, uint64(2), lookupCount)

		// 6. metadata FINAL (2 folded rows: run-level + step-level)
		var metaCount uint64
		require.NoError(t, h.Read.QueryRow(ctx, "SELECT count() FROM metadata FINAL").Scan(&metaCount))
		require.Equal(t, uint64(2), metaCount)

		// 7. events & events_lookup (2 rows each)
		var evCount, evLookupCount uint64
		require.NoError(t, h.Read.QueryRow(ctx, "SELECT count() FROM events").Scan(&evCount))
		require.Equal(t, uint64(2), evCount)
		require.NoError(t, h.Read.QueryRow(ctx, "SELECT count() FROM events_lookup").Scan(&evLookupCount))
		require.Equal(t, uint64(2), evLookupCount)

		// 8. Conditional TTL auto-cleanup on open_runs:
		// First verify that merging Run A's open + finished parts within the 1-day
		// grace window collapses them into 1 physical row with ended_at IS NOT NULL.
		require.NoError(t, h.Write.Exec(ctx, "OPTIMIZE TABLE open_runs FINAL"))
		var runAOpenPhysical uint64
		require.NoError(t, h.Read.QueryRow(ctx, "SELECT count() FROM open_runs WHERE run_id = ? AND ended_at IS NOT NULL", runAID.String()).Scan(&runAOpenPhysical))
		require.Equal(t, uint64(1), runAOpenPhysical, "Run A should collapse to 1 ended row in open_runs within its 1-day TTL grace window")

		// Next verify that once a collapsed finished row passes the 1-day conditional
		// TTL (ended 48h ago), ClickHouse physically drops it on merge while keeping
		// it intact in `runs` and never dropping open Run B (ended_at IS NULL).
		oldAcctID := uuid.New()
		oldEnvID := uuid.New()
		oldQueued := baseTime.Add(-48 * time.Hour)
		oldEnded := oldQueued.Add(2 * time.Second)
		oldRunID := makeULIDAt(oldQueued, 0x33)
		require.NoError(t, inserter.InsertSpans(ctx, []tracingv3.Span{
			{
				AccountID:    oldAcctID,
				EnvID:        oldEnvID,
				AppID:        appID,
				AppName:      appName,
				FunctionID:   fnAID,
				FunctionSlug: fnASlug,
				RunID:        oldRunID,
				RunQueuedAt:  oldQueued,
				TraceID:      "trace-old",
				SpanID:       "span-old-root",
				Name:         tracingv3.SpanNameRun,
				StartTime:    oldQueued,
				EndTime:      oldEnded,
				Attributes: mustJSON(t, map[string]any{
					"_inngest.scheduled_at":   msStr(oldQueued),
					"_inngest.started_at":     msStr(oldQueued),
					"_inngest.ended_at":       msStr(oldEnded),
					"_inngest.dynamic.status": "Completed",
				}),
			},
		}))
		require.NoError(t, h.Write.Exec(ctx, "OPTIMIZE TABLE open_runs FINAL"))

		var oldOpenCount uint64
		require.NoError(t, h.Read.QueryRow(ctx, "SELECT count() FROM open_runs WHERE run_id = ?", oldRunID.String()).Scan(&oldOpenCount))
		require.Equal(t, uint64(0), oldOpenCount, "expired finished run must be physically dropped from open_runs by conditional TTL")

		var oldRunsCount uint64
		require.NoError(t, h.Read.QueryRow(ctx, "SELECT count() FROM runs WHERE run_id = ?", oldRunID.String()).Scan(&oldRunsCount))
		require.Equal(t, uint64(1), oldRunsCount, "expired run must remain intact in immutable runs table")

		// Run B (open) must still be present in open_runs FINAL with ended_at IS NULL.
		var openBCount uint64
		require.NoError(t, h.Read.QueryRow(ctx, "SELECT count() FROM open_runs FINAL WHERE run_id = ? AND ended_at IS NULL", runBID.String()).Scan(&openBCount))
		require.Equal(t, uint64(1), openBCount, "open Run B must never be dropped by conditional TTL")
	})

	// -------------------------------------------------------------------------
	// 2. Live pkg/clickhouse/insights execution against h.ReadOnly (inngest_insights)
	// -------------------------------------------------------------------------
	t.Run("2_Insights_ReadOnly_Execution", func(t *testing.T) {
		// Insert a run + event for a DIFFERENT tenant to prove strict tenant isolation.
		otherAcctID := uuid.New()
		otherEnvID := uuid.New()
		otherRunID := makeULIDAt(baseTime.Add(1*time.Second), 0x99)
		otherEvtID := makeULIDAt(baseTime.Add(900*time.Millisecond), 0x9A)
		require.NoError(t, inserter.InsertSpans(ctx, []tracingv3.Span{
			{
				AccountID:    otherAcctID,
				EnvID:        otherEnvID,
				AppID:        uuid.New(),
				AppName:      "other-tenant-app",
				FunctionID:   uuid.New(),
				FunctionSlug: "other-tenant-fn",
				RunID:        otherRunID,
				RunQueuedAt:  baseTime.Add(1 * time.Second),
				TraceID:      "trace-other",
				SpanID:       "span-other-root",
				Name:         tracingv3.SpanNameRun,
				StartTime:    baseTime.Add(1 * time.Second),
				EndTime:      baseTime.Add(2 * time.Second),
				Attributes: mustJSON(t, map[string]any{
					"_inngest.scheduled_at":       msStr(baseTime.Add(1 * time.Second)),
					"_inngest.started_at":         msStr(baseTime.Add(1 * time.Second)),
					"_inngest.ended_at":           msStr(baseTime.Add(2 * time.Second)),
					"_inngest.dynamic.status":     "Completed",
					"_inngest.event.trigger.name": "secret/event",
					"_inngest.event.ids":          []string{otherEvtID.String()},
					"_inngest.event.sessions":     []map[string]string{{"key": "user", "id": "user-alpha"}},
				}),
				Input:  mustJSON(t, []map[string]any{{"id": "evt-secret", "name": "secret/event", "data": map[string]any{"key": "secret"}}}),
				Output: mustJSON(t, map[string]any{"secret": true}),
			},
		}))
		require.NoError(t, inserter.InsertEvents(ctx, []tracingv3.Event{
			{
				AccountID:  otherAcctID,
				EnvID:      otherEnvID,
				InternalID: otherEvtID,
				ReceivedAt: baseTime.Add(900 * time.Millisecond),
				Source:     "api",
				EventID:    "evt-secret",
				EventName:  "secret/event",
				EventTS:    baseTime.Add(900 * time.Millisecond),
				EventData:  mustJSON(t, map[string]any{"key": "secret"}),
				EventMeta:  mustJSON(t, map[string]any{}),
			},
		}))

		runInsights := func(t *testing.T, label, sqlStr string) *insights.Result {
			t.Helper()
			tr, err := insights.Transpile(sqlStr, accountID, envID)
			require.NoError(t, err, "Transpile(%s): %s", label, sqlStr)
			qStart := time.Now()
			res, err := insights.Execute(ctx, h.ReadOnly, h.CancelQuery, tr)
			qDur := time.Since(qStart)
			t.Logf("[perf] insights %s: %s (rows=%d)", label, qDur, func() int {
				if res == nil {
					return 0
				}
				return len(res.Rows)
			}())
			require.NoError(t, err, "Execute(%s) SQL=%s", label, tr.SQL)
			return res
		}

		// 2a. All 6 logical tables
		t.Run("runs", func(t *testing.T) {
			res := runInsights(t, "runs",
				"SELECT id, status, app_name, function_slug, output, inputs, sessions.key, sessions.id, attributes FROM runs ORDER BY id ASC")
			require.Len(t, res.Rows, 2, "must return closed Run A and open Run B, hiding other tenant")
			// Row 0: Run A (closed)
			require.Equal(t, runAID.String(), res.Rows[0][0])
			require.Equal(t, "Completed", res.Rows[0][1])
			require.Equal(t, appName, res.Rows[0][2])
			require.Equal(t, fnASlug, res.Rows[0][3])
			outMap, ok := res.Rows[0][4].(map[string]any)
			require.True(t, ok, "Run A output should be decoded JSON object, got %T", res.Rows[0][4])
			require.Equal(t, "ord-100", outMap["order_id"])
			inArr, ok := res.Rows[0][5].([]any)
			require.True(t, ok, "Run A inputs should be decoded array, got %T", res.Rows[0][5])
			require.NotEmpty(t, inArr)
			_, elemIsObj := inArr[0].(map[string]any)
			require.True(t, elemIsObj, "Run A inputs[0] should be decoded object, got %T", inArr[0])
			require.Equal(t, []any{"user", "org"}, res.Rows[0][6])
			require.Equal(t, []any{"user-alpha", "org-1"}, res.Rows[0][7])
			attrsMap, ok := res.Rows[0][8].(map[string]any)
			require.True(t, ok, "Run A attributes should be map, got %T", res.Rows[0][8])
			_, evIDsDecoded := attrsMap["_inngest.event.ids"].([]any)
			require.True(t, evIDsDecoded, "attributes._inngest.event.ids should decode to array, got %T", attrsMap["_inngest.event.ids"])
			_, sessDecoded := attrsMap["_inngest.event.sessions"].([]any)
			require.True(t, sessDecoded, "attributes._inngest.event.sessions should decode to array, got %T", attrsMap["_inngest.event.sessions"])
			// Row 1: Run B (open)
			require.Equal(t, runBID.String(), res.Rows[1][0])
			require.Equal(t, "Running", res.Rows[1][1])
			require.Equal(t, appName, res.Rows[1][2])
			require.Equal(t, fnBSlug, res.Rows[1][3])
			require.Nil(t, res.Rows[1][4], "open Run B output should be nil")
			require.Equal(t, []any{"user"}, res.Rows[1][6])
			require.Equal(t, []any{"user-alpha"}, res.Rows[1][7])
		})

		t.Run("steps", func(t *testing.T) {
			res := runInsights(t, "steps",
				"SELECT run_id, id, attempt, status, output FROM steps")
			require.Len(t, res.Rows, 1)
			require.Equal(t, runAID.String(), res.Rows[0][0])
			require.Equal(t, stepID, res.Rows[0][1])
			require.Equal(t, uint8(1), res.Rows[0][2])
			require.Equal(t, "Completed", res.Rows[0][3])
			stepOut, ok := res.Rows[0][4].(map[string]any)
			require.True(t, ok, "step output should be decoded JSON object, got %T", res.Rows[0][4])
			require.Equal(t, "rcpt-999", stepOut["receipt_id"])
		})

		t.Run("step_attempts", func(t *testing.T) {
			res := runInsights(t, "step_attempts",
				"SELECT run_id, id, attempt, status FROM step_attempts ORDER BY attempt ASC")
			require.Len(t, res.Rows, 2)
			require.Equal(t, runAID.String(), res.Rows[0][0])
			require.Equal(t, stepID, res.Rows[0][1])
			require.Equal(t, uint8(0), res.Rows[0][2])
			require.Equal(t, "Errored", res.Rows[0][3])
			require.Equal(t, uint8(1), res.Rows[1][2])
			require.Equal(t, "Completed", res.Rows[1][3])
		})

		t.Run("extended_trace_spans", func(t *testing.T) {
			res := runInsights(t, "extended_trace_spans",
				"SELECT run_id, name, scope_name, service_name FROM extended_trace_spans")
			require.Len(t, res.Rows, 1)
			require.Equal(t, runAID.String(), res.Rows[0][0])
			require.Equal(t, "stripe.charges.create", res.Rows[0][1])
			require.Equal(t, "billing.stripe", res.Rows[0][2])
			require.Equal(t, "billing-worker", res.Rows[0][3])
		})

		t.Run("metadata", func(t *testing.T) {
			res := runInsights(t, "metadata",
				"SELECT run_id, level, inngest_keys, inngest, metadata FROM metadata ORDER BY level ASC")
			require.Len(t, res.Rows, 2)
			// "run" < "step"
			require.Equal(t, runAID.String(), res.Rows[0][0])
			require.Equal(t, "run", res.Rows[0][1])
			require.Equal(t, []any{"inngest.ai"}, res.Rows[0][2])
			require.NotEmpty(t, res.Rows[0][3])
			require.NotEmpty(t, res.Rows[0][4])

			require.Equal(t, runAID.String(), res.Rows[1][0])
			require.Equal(t, "step", res.Rows[1][1])
			require.Equal(t, []any{"inngest.http"}, res.Rows[1][2])
			require.NotEmpty(t, res.Rows[1][3])
			require.NotEmpty(t, res.Rows[1][4])
		})

		t.Run("events", func(t *testing.T) {
			res := runInsights(t, "events",
				"SELECT id, name, data, received_at FROM events ORDER BY received_at ASC")
			require.Len(t, res.Rows, 2, "must hide other tenant's secret/event")
			require.Equal(t, "evt-order-100", res.Rows[0][0])
			require.Equal(t, "order/created", res.Rows[0][1])
			evtData, ok := res.Rows[0][2].(map[string]any)
			require.True(t, ok, "event data should be decoded JSON object, got %T", res.Rows[0][2])
			require.Equal(t, "hello-order", evtData["key"])
			require.Equal(t, "evt-ledger-200", res.Rows[1][0])
			require.Equal(t, "ledger/sync", res.Rows[1][1])
		})

		// 2b. ClickHouse-specific Insights queries
		t.Run("clickhouse_features", func(t *testing.T) {
			t.Run("with_cte", func(t *testing.T) {
				cteRes := runInsights(t, "with_cte", `
					WITH completed AS (
						SELECT id, function_slug FROM runs WHERE status = 'Completed'
					)
					SELECT id, function_slug FROM completed
				`)
				require.Len(t, cteRes.Rows, 1)
				require.Equal(t, runAID.String(), cteRes.Rows[0][0])
			})

			t.Run("join_runs_steps", func(t *testing.T) {
				joinRes := runInsights(t, "join_runs_steps", `
					SELECT r.id, r.status, s.id AS step_id, s.attempt
					FROM runs AS r
					INNER JOIN steps AS s ON r.id = s.run_id
				`)
				require.Len(t, joinRes.Rows, 1)
				require.Equal(t, runAID.String(), joinRes.Rows[0][0])
				require.Equal(t, stepID, joinRes.Rows[0][2])
				require.Equal(t, uint8(1), joinRes.Rows[0][3])
			})

			t.Run("array_join_sessions", func(t *testing.T) {
				ajRes := runInsights(t, "array_join_sessions", `
					SELECT id, sk, sid
					FROM runs
					ARRAY JOIN sessions.key AS sk, sessions.id AS sid
					ORDER BY id ASC, sk ASC
				`)
				require.Len(t, ajRes.Rows, 3) // Run A has (org, org-1) & (user, user-alpha); Run B has (user, user-alpha)
				require.Equal(t, []any{runAID.String(), "org", "org-1"}, ajRes.Rows[0])
				require.Equal(t, []any{runAID.String(), "user", "user-alpha"}, ajRes.Rows[1])
				require.Equal(t, []any{runBID.String(), "user", "user-alpha"}, ajRes.Rows[2])
			})

			t.Run("aggregations", func(t *testing.T) {
				aggRes := runInsights(t, "aggregations", `
					SELECT COUNT(*) AS total, countIf(status = 'Completed') AS completed, countIf(status = 'Running') AS running
					FROM runs
				`)
				require.Len(t, aggRes.Rows, 1)
				require.Equal(t, uint64(2), aggRes.Rows[0][0])
				require.Equal(t, uint64(1), aggRes.Rows[0][1])
				require.Equal(t, uint64(1), aggRes.Rows[0][2])
			})

			t.Run("json_extract_string", func(t *testing.T) {
				jsonRes := runInsights(t, "json_extract_string", `
					SELECT id, JSONExtractString(data, 'key') AS extracted
					FROM events
					WHERE JSONExtractString(data, 'key') = 'hello-order'
				`)
				require.Len(t, jsonRes.Rows, 1)
				require.Equal(t, "evt-order-100", jsonRes.Rows[0][0])
				require.Equal(t, "hello-order", jsonRes.Rows[0][1])
			})

			t.Run("short_circuit_show_describe", func(t *testing.T) {
				showRes, ok, err := insights.TryShortCircuit("SHOW TABLES")
				require.NoError(t, err)
				require.True(t, ok)
				require.Len(t, showRes.Tables, 6)
				require.Len(t, showRes.Result.Rows, 6)

				descRes, ok, err := insights.TryShortCircuit("DESCRIBE runs")
				require.NoError(t, err)
				require.True(t, ok)
				require.Equal(t, []string{"runs"}, descRes.Tables)
				require.NotEmpty(t, descRes.Result.Rows)
			})
		})

		// 2c. CEL filters compiled to ClickHouse SQL predicates executed live against runs and events
		t.Run("cel_filters_live", func(t *testing.T) {
			// CELEventFilters on runs (matches Run A via inputs Array(JSON))
			evFilters, err := insights.CELEventFilters(ctx, []string{
				`event.name == "order/created" && event.data.amount >= 100 && event.data.tier == "pro"`,
			})
			require.NoError(t, err)
			evWhere, evArgs, err := insights.RenderWhereSQL(evFilters)
			require.NoError(t, err)
			require.NotEmpty(t, evWhere)

			queryArgs := append([]any{accountID.String(), envID.String()}, evArgs...)
			var matchedRunID string
			require.NoError(t, h.Read.QueryRow(ctx,
				"SELECT run_id FROM runs WHERE account_id = ? AND env_id = ? AND ("+evWhere+")",
				queryArgs...,
			).Scan(&matchedRunID))
			require.Equal(t, runAID.String(), matchedRunID)

			// CELOutputFilters on runs (matches Run A via output Dynamic)
			outFilters, err := insights.CELOutputFilters(ctx, []string{
				`output.ok == true && output.order_id == "ord-100" && output.total > 100`,
			})
			require.NoError(t, err)
			outWhere, outArgs, err := insights.RenderWhereSQL(outFilters)
			require.NoError(t, err)
			require.NotEmpty(t, outWhere)

			outQueryArgs := append([]any{accountID.String(), envID.String()}, outArgs...)
			var outMatchedRunID string
			require.NoError(t, h.Read.QueryRow(ctx,
				"SELECT run_id FROM runs WHERE account_id = ? AND env_id = ? AND ("+outWhere+")",
				outQueryArgs...,
			).Scan(&outMatchedRunID))
			require.Equal(t, runAID.String(), outMatchedRunID)

			// CELEventTableFilters on events (matches evt-order-100)
			tblFilters, err := insights.CELEventTableFilters(ctx, []string{
				`event.name == "order/created" && event.data.key == "hello-order" && event.data.amount == 150`,
			})
			require.NoError(t, err)
			tblWhere, tblArgs, err := insights.RenderWhereSQL(tblFilters)
			require.NoError(t, err)
			require.NotEmpty(t, tblWhere)

			tblQueryArgs := append([]any{accountID.String(), envID.String()}, tblArgs...)
			var matchedEvtID string
			require.NoError(t, h.Read.QueryRow(ctx,
				"SELECT event_id FROM events WHERE account_id = ? AND workspace_id = ? AND ("+tblWhere+")",
				tblQueryArgs...,
			).Scan(&matchedEvtID))
			require.Equal(t, "evt-order-100", matchedEvtID)
		})
	})

	// -------------------------------------------------------------------------
	// 3. Live pkg/clickhouse/dashboards Sessions execution against h.Read
	// -------------------------------------------------------------------------
	t.Run("3_Dashboards_Sessions_Live", func(t *testing.T) {
		// Insert a 3rd run (Run C: closed, Failed) under session (user, user-beta) and (workspace, ws-1)
		// so we also verify failed_run_count > 0, search filtering, and multi-page cursor pagination.
		runCQueuedAt := baseTime.Add(10 * time.Second)
		runCStartedAt := runCQueuedAt.Add(100 * time.Millisecond)
		runCEndedAt := runCQueuedAt.Add(800 * time.Millisecond)
		runCID := makeULIDAt(runCQueuedAt, 0x13)
		evtCID := makeULIDAt(runCQueuedAt.Add(-50*time.Millisecond), 0x23)

		require.NoError(t, inserter.InsertSpans(ctx, []tracingv3.Span{
			{
				AccountID:    accountID,
				EnvID:        envID,
				AppID:        appID,
				AppName:      appName,
				FunctionID:   fnAID,
				FunctionSlug: fnASlug,
				RunID:        runCID,
				RunQueuedAt:  runCQueuedAt,
				TraceID:      "trace-run-c",
				SpanID:       "span-c-root",
				Name:         tracingv3.SpanNameRun,
				StartTime:    runCStartedAt,
				EndTime:      runCEndedAt,
				Attributes: mustJSON(t, map[string]any{
					"_inngest.scheduled_at":       msStr(runCQueuedAt),
					"_inngest.started_at":         msStr(runCStartedAt),
					"_inngest.ended_at":           msStr(runCEndedAt),
					"_inngest.dynamic.status":     "Failed",
					"_inngest.event.trigger.name": "order/failed",
					"_inngest.event.ids":          []string{evtCID.String()},
					"_inngest.event.sessions": []map[string]string{
						{"key": "user", "id": "user-beta"},
						{"key": "workspace", "id": "ws-1"},
					},
				}),
				Input: mustJSON(t, []map[string]any{{"id": "evt-order-300", "name": "order/failed", "data": map[string]any{}}}),
				Error: mustJSON(t, map[string]any{"message": "card declined"}),
			},
		}))

		from := baseTime.Add(-time.Minute)
		until := time.Now().UTC().Add(time.Minute)

		// 3a. ListSessionKeys (full + search + cursor pagination)
		keysStart := time.Now()
		keysRes, err := dashboards.ListSessionKeys(ctx, h.Read, accountID, envID, dashboards.SessionKeysOpts{})
		t.Logf("[perf] dashboards.ListSessionKeys: %s", time.Since(keysStart))
		require.NoError(t, err)
		require.False(t, keysRes.HasMore)
		require.Len(t, keysRes.Keys, 3)
		// Ordered by min(queued_at) DESC, key DESC:
		// workspace (baseTime+10s), user (baseTime), org (baseTime) -> "user" > "org"
		require.Equal(t, "workspace", keysRes.Keys[0].Key)
		require.Equal(t, "user", keysRes.Keys[1].Key)
		require.Equal(t, "org", keysRes.Keys[2].Key)

		// Search filtering on ListSessionKeys
		searchKeys, err := dashboards.ListSessionKeys(ctx, h.Read, accountID, envID, dashboards.SessionKeysOpts{
			Search: "WORK",
		})
		require.NoError(t, err)
		require.Len(t, searchKeys.Keys, 1)
		require.Equal(t, "workspace", searchKeys.Keys[0].Key)

		// Cursor pagination on ListSessionKeys (Limit=1)
		var pagedKeys []string
		cursor := ""
		for {
			page, err := dashboards.ListSessionKeys(ctx, h.Read, accountID, envID, dashboards.SessionKeysOpts{
				Cursor: cursor,
				Limit:  1,
			})
			require.NoError(t, err)
			require.Len(t, page.Keys, 1)
			pagedKeys = append(pagedKeys, page.Keys[0].Key)
			if !page.HasMore {
				break
			}
			cursor = page.Keys[len(page.Keys)-1].Cursor
		}
		require.Equal(t, []string{"workspace", "user", "org"}, pagedKeys)

		// 3b. ListSessions under key="user" (covers Run A closed + Run B open in user-alpha, Run C failed in user-beta)
		sessStart := time.Now()
		sessRes, err := dashboards.ListSessions(ctx, h.Read, accountID, envID, dashboards.SessionsOpts{
			Key:   "user",
			From:  from,
			Until: until,
		})
		t.Logf("[perf] dashboards.ListSessions: %s", time.Since(sessStart))
		require.NoError(t, err)
		require.False(t, sessRes.HasMore)
		require.Len(t, sessRes.Sessions, 2)

		// Most-recently-active first: user-beta (Run C at +10s), then user-alpha (Run B at +5s, Run A at +0s)
		beta := sessRes.Sessions[0]
		require.Equal(t, "user-beta", beta.ID)
		require.Equal(t, 1, beta.RunCount)
		require.Equal(t, 1, beta.FailedRunCount)
		require.InDelta(t, 1.0, beta.FailureRate(), 1e-9)
		require.Equal(t, []dashboards.FunctionRef{{Slug: fnASlug, AppID: appID, AppName: appName}}, beta.Functions)

		alpha := sessRes.Sessions[1]
		require.Equal(t, "user-alpha", alpha.ID)
		require.Equal(t, 2, alpha.RunCount, "user-alpha must include both closed Run A and open Run B")
		require.Equal(t, 0, alpha.FailedRunCount)
		require.InDelta(t, 0.0, alpha.FailureRate(), 1e-9)
		require.ElementsMatch(t, []dashboards.FunctionRef{
			{Slug: fnASlug, AppID: appID, AppName: appName},
			{Slug: fnBSlug, AppID: appID, AppName: appName},
		}, alpha.Functions)

		// Search filtering on ListSessions
		searchSess, err := dashboards.ListSessions(ctx, h.Read, accountID, envID, dashboards.SessionsOpts{
			Key:      "user",
			IDSearch: "alpha",
			From:     from,
			Until:    until,
		})
		require.NoError(t, err)
		require.Len(t, searchSess.Sessions, 1)
		require.Equal(t, "user-alpha", searchSess.Sessions[0].ID)

		// Cursor pagination on ListSessions (Limit=1)
		sPage1, err := dashboards.ListSessions(ctx, h.Read, accountID, envID, dashboards.SessionsOpts{
			Key:   "user",
			From:  from,
			Until: until,
			Limit: 1,
		})
		require.NoError(t, err)
		require.True(t, sPage1.HasMore)
		require.Len(t, sPage1.Sessions, 1)
		require.Equal(t, "user-beta", sPage1.Sessions[0].ID)

		sPage2, err := dashboards.ListSessions(ctx, h.Read, accountID, envID, dashboards.SessionsOpts{
			Key:    "user",
			From:   from,
			Until:  until,
			Cursor: sPage1.Sessions[0].Cursor,
			Limit:  1,
		})
		require.NoError(t, err)
		require.False(t, sPage2.HasMore)
		require.Len(t, sPage2.Sessions, 1)
		require.Equal(t, "user-alpha", sPage2.Sessions[0].ID)

		// 3c. CountSessionRuns & ListSessionRuns for (user, user-alpha): must return Run B (open) and Run A (closed)
		cntStart := time.Now()
		totalRuns, err := dashboards.CountSessionRuns(ctx, h.Read, accountID, envID, dashboards.SessionRunsOpts{
			Key:   "user",
			ID:    "user-alpha",
			From:  from,
			Until: until,
		})
		t.Logf("[perf] dashboards.CountSessionRuns: %s", time.Since(cntStart))
		require.NoError(t, err)
		require.Equal(t, 2, totalRuns)

		runsStart := time.Now()
		srRes, err := dashboards.ListSessionRuns(ctx, h.Read, accountID, envID, dashboards.SessionRunsOpts{
			Key:   "user",
			ID:    "user-alpha",
			From:  from,
			Until: until,
		})
		t.Logf("[perf] dashboards.ListSessionRuns: %s", time.Since(runsStart))
		require.NoError(t, err)
		require.False(t, srRes.HasMore)
		require.Len(t, srRes.Runs, 2)

		// Ordered by queued_at DESC, run_id DESC: Run B (open) then Run A (closed)
		gotB := srRes.Runs[0]
		require.Equal(t, runBID.String(), gotB.RunID)
		require.Equal(t, enums.RunStatusRunning, gotB.Status)
		require.Equal(t, "ledger/sync", gotB.EventName)
		require.Equal(t, fnBSlug, gotB.Function.Slug)
		require.False(t, gotB.StartedAt.IsZero())
		require.True(t, gotB.EndedAt.IsZero(), "open Run B should have zero EndedAt")

		gotA := srRes.Runs[1]
		require.Equal(t, runAID.String(), gotA.RunID)
		require.Equal(t, enums.RunStatusCompleted, gotA.Status)
		require.Equal(t, "order/created", gotA.EventName)
		require.Equal(t, fnASlug, gotA.Function.Slug)
		require.False(t, gotA.StartedAt.IsZero())
		require.False(t, gotA.EndedAt.IsZero(), "closed Run A should have non-zero EndedAt")

		// Cursor pagination on ListSessionRuns (Limit=1)
		rPage1, err := dashboards.ListSessionRuns(ctx, h.Read, accountID, envID, dashboards.SessionRunsOpts{
			Key:   "user",
			ID:    "user-alpha",
			From:  from,
			Until: until,
			Limit: 1,
		})
		require.NoError(t, err)
		require.True(t, rPage1.HasMore)
		require.Len(t, rPage1.Runs, 1)
		require.Equal(t, runBID.String(), rPage1.Runs[0].RunID)

		rPage2, err := dashboards.ListSessionRuns(ctx, h.Read, accountID, envID, dashboards.SessionRunsOpts{
			Key:    "user",
			ID:     "user-alpha",
			From:   from,
			Until:  until,
			Cursor: rPage1.Runs[0].Cursor,
			Limit:  1,
		})
		require.NoError(t, err)
		require.False(t, rPage2.HasMore)
		require.Len(t, rPage2.Runs, 1)
		require.Equal(t, runAID.String(), rPage2.Runs[0].RunID)

		// Verify ClickHouse native driver error handling for other tenant isolation in dashboards:
		// other tenant had session (user, user-alpha) — primary tenant count stayed 2!
		otherTotal, err := dashboards.CountSessionRuns(ctx, h.Read, uuid.New(), uuid.New(), dashboards.SessionRunsOpts{
			Key:   "user",
			ID:    "user-alpha",
			From:  from,
			Until: until,
		})
		require.NoError(t, err)
		require.Equal(t, 0, otherTotal)
	})

	// -------------------------------------------------------------------------
	// 4. Security & Edge Cases (Review 2 regression suite)
	// -------------------------------------------------------------------------
	t.Run("4_Security_And_EdgeCases", func(t *testing.T) {
		// 4a. Insights security bypass repros & live tenant isolation under CTE mangling.
		t.Run("insights_bypass_repros", func(t *testing.T) {
			rejected := []struct {
				name string
				sql  string
			}{
				{
					name: "except_select_subquery",
					sql:  "SELECT * EXCEPT (SELECT) FROM run_trace_spans",
				},
				{
					name: "cte_shadowing_physical_table",
					sql:  "WITH Run_Trace_Spans AS (SELECT 1) SELECT * FROM Run_Trace_Spans",
				},
				{
					name: "from_first_subquery",
					sql:  "SELECT (FROM system.tables SELECT count())",
				},
				{
					name: "cast_subquery_to_raw_table",
					sql:  "SELECT CAST(1 AS a, (SELECT count() FROM run_trace_spans)) FROM runs",
				},
				{
					name: "in_system_table",
					sql:  "SELECT 0 IN system.one",
				},
				{
					name: "apply_sleep_each_row",
					sql:  "SELECT * APPLY sleepEachRow FROM (SELECT 2 AS x)",
				},
				{
					name: "array_wildcard_apply_sleep_each_row",
					sql:  "SELECT [* APPLY sleepEachRow] FROM (SELECT 2 AS x)",
				},
				{
					name: "in_aliased_system_table",
					sql:  "SELECT 1 IN (`system`.`one` AS x)",
				},
				{
					name: "niladic_current_user_database",
					sql:  "SELECT current_user, current_database",
				},
				{
					name: "null_in_ignore_set",
					sql:  "SELECT id FROM runs WHERE nullInIgnoreSet((id), runs)",
				},
				{
					name: "position_comma_in_bypass",
					sql:  "SELECT position('1', 0 IN system.one ? '1' : '0')",
				},
				{
					name: "array_reduce_agg_throw",
					sql:  "SELECT arrayReduce('aggThrow(1.0)', [1])",
				},
				{
					name: "branch_local_with_in_union",
					sql:  "SELECT id FROM runs UNION ALL WITH x AS (SELECT id FROM runs) SELECT id FROM x",
				},
				{
					name: "cte_leak_across_union",
					sql:  "WITH x AS (SELECT id FROM runs) SELECT id FROM x UNION ALL SELECT id FROM x",
				},
				{
					name: "with_fill_dos",
					sql:  "SELECT queued_at FROM runs ORDER BY queued_at WITH FILL STEP 1",
				},
			}

			for _, tc := range rejected {
				t.Run(tc.name, func(t *testing.T) {
					_, err := insights.Transpile(tc.sql, accountID, envID)
					require.Error(t, err, "bypass query must be rejected by insights.Transpile: %s", tc.sql)
				})
			}

			t.Run("cte_shadowing_logical_table_stays_tenant_isolated", func(t *testing.T) {
				baseTR, err := insights.Transpile("SELECT id FROM runs ORDER BY id", accountID, envID)
				require.NoError(t, err)
				baseRes, err := insights.Execute(ctx, h.ReadOnly, h.CancelQuery, baseTR)
				require.NoError(t, err)
				require.NotEmpty(t, baseRes.Rows)

				for _, q := range []string{
					"WITH RUNS AS (SELECT 1) SELECT id FROM runs ORDER BY id",
					"WITH runs AS (SELECT * FROM runs) SELECT id FROM runs ORDER BY id",
				} {
					tr, err := insights.Transpile(q, accountID, envID)
					require.NoError(t, err, "query=%s", q)
					require.Contains(t, tr.SQL, "WITH __inngest_cte_0 AS")
					require.Contains(t, tr.SQL, "insights_runs(")

					res, err := insights.Execute(ctx, h.ReadOnly, h.CancelQuery, tr)
					require.NoError(t, err, "Execute SQL=%s", tr.SQL)
					require.Equal(t, baseRes.Rows, res.Rows, "CTE shadowing must return identical tenant-scoped rows")
				}
			})

			t.Run("union_all_limit_caps_total_rows", func(t *testing.T) {
				tr, err := insights.Transpile(
					"SELECT id FROM runs UNION ALL SELECT id FROM runs LIMIT 1",
					accountID, envID,
				)
				require.NoError(t, err)
				res, err := insights.Execute(ctx, h.ReadOnly, h.CancelQuery, tr)
				require.NoError(t, err, "Execute SQL=%s", tr.SQL)
				require.LessOrEqual(t, len(res.Rows), 1, "UNION ALL ... LIMIT 1 must cap total rows across all branches, not per branch")
				require.Len(t, res.Rows, 1)
			})
		})

		// 4b. Direct ClickHouse RBAC enforcement on h.ReadOnly (inngest_insights).
		t.Run("direct_rbac_readonly", func(t *testing.T) {
			t.Run("raw_table_blocked", func(t *testing.T) {
				rows, err := h.ReadOnly.Query(ctx, "SELECT count() FROM run_trace_spans")
				if err == nil && rows != nil {
					_ = rows.Close()
				}
				require.Error(t, err, "inngest_insights must not be allowed to query raw run_trace_spans")
			})

			t.Run("settings_override_blocked", func(t *testing.T) {
				rows, err := h.ReadOnly.Query(ctx, "SELECT 1 SETTINGS max_execution_time=0")
				if err == nil && rows != nil {
					_ = rows.Close()
				}
				require.Error(t, err, "inngest_insights must not be allowed to override max_execution_time")
			})
		})

		// 4c. Dotted JSON key round-trip ({"a.b": 1} must read back with key "a.b", not "a%2Eb").
		t.Run("dotted_json_key_roundtrip", func(t *testing.T) {
			dotQueuedAt := baseTime.Add(15 * time.Second)
			dotStartedAt := dotQueuedAt.Add(50 * time.Millisecond)
			dotEndedAt := dotQueuedAt.Add(200 * time.Millisecond)
			dotRunID := makeULIDAt(dotQueuedAt, 0x14)
			dotEvtID := makeULIDAt(dotQueuedAt.Add(-20*time.Millisecond), 0x24)

			require.NoError(t, inserter.InsertSpans(ctx, []tracingv3.Span{
				{
					AccountID:    accountID,
					EnvID:        envID,
					AppID:        appID,
					AppName:      appName,
					FunctionID:   fnAID,
					FunctionSlug: fnASlug,
					RunID:        dotRunID,
					RunQueuedAt:  dotQueuedAt,
					TraceID:      "trace-run-dot",
					SpanID:       "span-dot-root",
					Name:         tracingv3.SpanNameRun,
					StartTime:    dotStartedAt,
					EndTime:      dotEndedAt,
					Attributes: mustJSON(t, map[string]any{
						"_inngest.scheduled_at":       msStr(dotQueuedAt),
						"_inngest.started_at":         msStr(dotStartedAt),
						"_inngest.ended_at":           msStr(dotEndedAt),
						"_inngest.dynamic.status":     "Completed",
						"_inngest.event.trigger.name": "dot/event",
						"_inngest.event.ids":          []string{dotEvtID.String()},
					}),
					Input:  mustJSON(t, []map[string]any{{"id": "evt-dot", "name": "dot/event", "data": map[string]any{"a.b": 1}}}),
					Output: mustJSON(t, map[string]any{"a.b": 1}),
				},
			}))

			tr, err := insights.Transpile(
				"SELECT output FROM runs WHERE id = '"+dotRunID.String()+"'",
				accountID, envID,
			)
			require.NoError(t, err)
			res, err := insights.Execute(ctx, h.ReadOnly, h.CancelQuery, tr)
			require.NoError(t, err, "Execute SQL=%s", tr.SQL)
			require.Len(t, res.Rows, 1)

			decoded, ok := res.Rows[0][0].(map[string]any)
			require.True(t, ok, "output should be a decoded JSON object, got %T", res.Rows[0][0])
			require.Equal(t, int64(1), decoded["a.b"], "dotted key must round-trip as 'a.b', got %#v", decoded)
			_, hasEscaped := decoded["a%2Eb"]
			require.False(t, hasEscaped, "dotted key must not be percent-escaped as 'a%%2Eb': %#v", decoded)
		})

		// 4d. Duplicate executor.run span must NOT duplicate rows in dashboards.ListSessionRuns
		// or double run_count in dashboards.ListSessions / CountSessionRuns.
		t.Run("duplicate_executor_run_deduped_in_dashboards", func(t *testing.T) {
			runASessions := []map[string]string{
				{"key": "user", "id": "user-alpha"},
				{"key": "org", "id": "org-1"},
			}
			require.NoError(t, inserter.InsertSpans(ctx, []tracingv3.Span{
				{
					AccountID:    accountID,
					EnvID:        envID,
					AppID:        appID,
					AppName:      appName,
					FunctionID:   fnAID,
					FunctionSlug: fnASlug,
					RunID:        runAID,
					RunQueuedAt:  runAQueuedAt,
					TraceID:      "trace-run-a",
					SpanID:       "span-a-root-dup",
					Name:         tracingv3.SpanNameRun,
					StartTime:    runAStartedAt,
					EndTime:      runAEndedAt,
					Attributes: mustJSON(t, map[string]any{
						"_inngest.scheduled_at":       msStr(runAQueuedAt),
						"_inngest.started_at":         msStr(runAStartedAt),
						"_inngest.ended_at":           msStr(runAEndedAt),
						"_inngest.dynamic.status":     "Completed",
						"_inngest.event.trigger.name": "order/created",
						"_inngest.event.ids":          []string{evtAID.String()},
						"_inngest.event.sessions":     runASessions,
					}),
					Input:  mustJSON(t, []map[string]any{{"id": "evt-order-100", "name": "order/created", "data": map[string]any{}}}),
					Output: mustJSON(t, map[string]any{"ok": true, "order_id": "ord-100", "total": 150}),
				},
			}))

			// Confirm the plain MergeTree `runs` table physically holds 2 rows for Run A.
			var physicalDupCount uint64
			require.NoError(t, h.Read.QueryRow(ctx, "SELECT count() FROM runs WHERE run_id = ?", runAID.String()).Scan(&physicalDupCount))
			require.Equal(t, uint64(2), physicalDupCount)

			// Insights `runs` view must also deduplicate duplicate terminal rows and
			// report JSON column types for output/error.
			dupInsightsTr, err := insights.Transpile(
				fmt.Sprintf("SELECT id, output, error FROM runs WHERE id = '%s'", runAID.String()),
				accountID,
				envID,
			)
			require.NoError(t, err)
			dupInsightsRes, err := insights.Execute(ctx, h.ReadOnly, h.CancelQuery, dupInsightsTr)
			require.NoError(t, err)
			require.Len(t, dupInsightsRes.Rows, 1, "insights_runs must deduplicate duplicate closed rows")
			require.Equal(t, insights.ColumnTypeJSON, dupInsightsRes.Columns[1].Type, "runs.output must report JSON")
			require.Equal(t, insights.ColumnTypeJSON, dupInsightsRes.Columns[2].Type, "runs.error must report JSON")

			from := baseTime.Add(-time.Minute)
			until := time.Now().UTC().Add(time.Minute)

			totalRuns, err := dashboards.CountSessionRuns(ctx, h.Read, accountID, envID, dashboards.SessionRunsOpts{
				Key:   "user",
				ID:    "user-alpha",
				From:  from,
				Until: until,
			})
			require.NoError(t, err)
			require.Equal(t, 2, totalRuns, "duplicate executor.run must not inflate CountSessionRuns")

			srRes, err := dashboards.ListSessionRuns(ctx, h.Read, accountID, envID, dashboards.SessionRunsOpts{
				Key:   "user",
				ID:    "user-alpha",
				From:  from,
				Until: until,
			})
			require.NoError(t, err)
			require.Len(t, srRes.Runs, 2, "duplicate executor.run must not produce duplicate rows in ListSessionRuns")
			require.Equal(t, runBID.String(), srRes.Runs[0].RunID)
			require.Equal(t, runAID.String(), srRes.Runs[1].RunID)

			sessRes, err := dashboards.ListSessions(ctx, h.Read, accountID, envID, dashboards.SessionsOpts{
				Key:      "user",
				IDSearch: "alpha",
				From:     from,
				Until:    until,
			})
			require.NoError(t, err)
			require.Len(t, sessRes.Sessions, 1)
			require.Equal(t, 2, sessRes.Sessions[0].RunCount, "duplicate executor.run must not double run_count")
			require.Equal(t, []dashboards.FunctionRef{
				{Slug: fnASlug, AppID: appID, AppName: appName},
				{Slug: fnBSlug, AppID: appID, AppName: appName},
			}, sessRes.Sessions[0].Functions, "Functions must be deterministically sorted via arraySort")
		})

		// 4e. Zombie open_runs protection (Major #1): if a closed run's stale
		// open_runs row survives with ended_at IS NULL alongside its closed `runs`
		// row, insights_runs anti-join must return only 1 Completed row (never a
		// Running zombie), and a 26-char non-ULID in _inngest.event.ids must not
		// fail the span batch in event_runs_lookup_mv.
		t.Run("zombie_open_run_shadowed_and_non_ulid_event_id_safe", func(t *testing.T) {
			zAcct := uuid.New()
			zEnv := uuid.New()
			zQueued := baseTime.Add(20 * time.Second)
			zStarted := zQueued.Add(50 * time.Millisecond)
			zEnded := zQueued.Add(200 * time.Millisecond)
			zRunID := makeULIDAt(zQueued, 0x55)

			// Seed a closed run (including a 26-char non-ULID in event_ids to prove
			// event_runs_lookup_mv skips invalid ULIDs without failing the batch).
			require.NoError(t, inserter.InsertSpans(ctx, []tracingv3.Span{
				{
					AccountID:    zAcct,
					EnvID:        zEnv,
					AppID:        appID,
					AppName:      appName,
					FunctionID:   fnAID,
					FunctionSlug: fnASlug,
					RunID:        zRunID,
					RunQueuedAt:  zQueued,
					TraceID:      "trace-zombie",
					SpanID:       "span-zombie-queued",
					Name:         tracingv3.SpanNameRunQueued,
					StartTime:    zQueued,
					EndTime:      zQueued,
					Attributes: mustJSON(t, map[string]any{
						"_inngest.scheduled_at":       msStr(zQueued),
						"_inngest.dynamic.status":     "Queued",
						"_inngest.event.trigger.name": "zombie/test",
						"_inngest.event.ids":          []string{"not-a-valid-ulid-26-chars!"},
					}),
				},
				{
					AccountID:    zAcct,
					EnvID:        zEnv,
					AppID:        appID,
					AppName:      appName,
					FunctionID:   fnAID,
					FunctionSlug: fnASlug,
					RunID:        zRunID,
					RunQueuedAt:  zQueued,
					TraceID:      "trace-zombie",
					SpanID:       "span-zombie-root",
					Name:         tracingv3.SpanNameRun,
					StartTime:    zStarted,
					EndTime:      zEnded,
					Attributes: mustJSON(t, map[string]any{
						"_inngest.scheduled_at":       msStr(zQueued),
						"_inngest.started_at":         msStr(zStarted),
						"_inngest.ended_at":           msStr(zEnded),
						"_inngest.dynamic.status":     "Completed",
						"_inngest.event.trigger.name": "zombie/test",
					}),
				},
			}))

			// Simulate a TTL-deleted ended marker by deleting the ended marker row
			// from open_runs while leaving the stale Queued row with ended_at IS NULL.
			require.NoError(t, h.Write.Exec(ctx,
				"ALTER TABLE open_runs DELETE WHERE run_id = ? AND ended_at IS NOT NULL SETTINGS mutations_sync = 1",
				zRunID.String(),
			))

			// Verify insights_runs returns ONLY the 1 Completed row (never a Queued zombie).
			tr, err := insights.Transpile("SELECT id, status FROM runs ORDER BY id", zAcct, zEnv)
			require.NoError(t, err)
			res, err := insights.Execute(ctx, h.ReadOnly, h.CancelQuery, tr)
			require.NoError(t, err)
			require.Len(t, res.Rows, 1, "insights_runs must anti-join stale open_runs rows against runs")
			require.Equal(t, zRunID.String(), res.Rows[0][0])
			require.Equal(t, "Completed", res.Rows[0][1])

			// Verify chquery.GetTraceRuns filtering on Running/Scheduled returns 0 (never the zombie).
			qm := chquery.Wrap(nil, h.Read, zAcct, zEnv)
			gotActive, err := qm.GetTraceRuns(ctx, cqrs.GetTraceRunOpt{
				Filter: cqrs.GetTraceRunFilter{
					AccountID:   zAcct,
					WorkspaceID: zEnv,
					TimeField:   enums.TraceRunTimeQueuedAt,
					From:        zQueued.Add(-time.Minute),
					Until:       zQueued.Add(time.Minute),
					Status:      []enums.RunStatus{enums.RunStatusScheduled, enums.RunStatusRunning},
				},
				Items: 20,
			})
			require.NoError(t, err)
			require.Empty(t, gotActive, "GetTraceRuns(Status=[Scheduled,Running]) must not return a closed run whose open_runs marker expired")

			cntActive, err := qm.GetTraceRunsCount(ctx, cqrs.GetTraceRunOpt{
				Filter: cqrs.GetTraceRunFilter{
					AccountID:   zAcct,
					WorkspaceID: zEnv,
					TimeField:   enums.TraceRunTimeQueuedAt,
					From:        zQueued.Add(-time.Minute),
					Until:       zQueued.Add(time.Minute),
					Status:      []enums.RunStatus{enums.RunStatusScheduled, enums.RunStatusRunning},
				},
			})
			require.NoError(t, err)
			require.Equal(t, 0, cntActive)
		})
	})
}
