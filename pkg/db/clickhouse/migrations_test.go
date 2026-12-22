package clickhouse_test

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	ch "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/clickhouse/driver"
	dbch "github.com/inngest/inngest/pkg/db/clickhouse"
	"github.com/oklog/ulid/v2"
)

func requireClickHouse(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("clickhouse"); err != nil {
		t.Skip("local clickhouse binary not found in PATH")
	}
}

func appliedGooseVersions(t *testing.T, ctx context.Context, h *driver.Handle) map[int64]bool {
	t.Helper()
	rows, err := h.Read.Query(ctx, "SELECT version_id FROM "+dbch.MigrationTableName+" WHERE is_applied = 1 AND version_id > 0")
	if err != nil {
		t.Fatalf("querying %s: %v", dbch.MigrationTableName, err)
	}
	defer func() { _ = rows.Close() }()

	versions := map[int64]bool{}
	for rows.Next() {
		var v int64
		if err := rows.Scan(&v); err != nil {
			t.Fatalf("scanning version_id: %v", err)
		}
		versions[v] = true
	}
	return versions
}

func TestMigrateIdempotentGrantsAndViewOnlyReadOnly(t *testing.T) {
	requireClickHouse(t)

	ctx := context.Background()
	h, err := driver.Open(ctx, driver.Options{
		Mode:    driver.ModeSubprocess,
		Persist: false,
	})
	if err != nil {
		t.Fatalf("driver.Open: %v", err)
	}
	defer func() { _ = h.Close(ctx) }()

	// First Migrate run applies 000001_baseline.sql with unconditional GRANT statements.
	if err := dbch.Migrate(ctx, h, dbch.MigrateOptions{}); err != nil {
		t.Fatalf("first Migrate: %v", err)
	}
	vers := appliedGooseVersions(t, ctx, h)
	if !vers[1] || len(vers) != 1 {
		t.Fatalf("expected versions {1}, got %v", vers)
	}

	// Second Migrate run must be completely idempotent.
	if err := dbch.Migrate(ctx, h, dbch.MigrateOptions{}); err != nil {
		t.Fatalf("second Migrate (idempotency check): %v", err)
	}

	// Verify exact table, MV, and Insights view names exist and zero _v3 names exist.
	rows, err := h.Read.Query(ctx, "SELECT name FROM system.tables WHERE database = currentDatabase()")
	if err != nil {
		t.Fatalf("querying system.tables: %v", err)
	}
	present := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scanning table name: %v", err)
		}
		if strings.Contains(name, "_v3") {
			t.Errorf("found forbidden _v3 suffix in object name %q", name)
		}
		present[name] = true
	}
	_ = rows.Close()

	expectedObjects := []string{
		// Tables
		"run_trace_spans",
		"runs",
		"open_runs",
		"run_step_attempts",
		"run_extended_trace_spans",
		"event_runs_lookup",
		"run_metadata",
		"metadata",
		"events",
		"events_lookup",
		// Materialized views
		"runs_mv",
		"open_runs_mv",
		"open_runs_final_mv",
		"run_step_attempts_mv",
		"run_extended_trace_spans_mv",
		"event_runs_lookup_mv",
		"metadata_mv",
		"events_lookup_mv",
		// Parameterized Insights views
		"insights_runs",
		"insights_step_attempts",
		"insights_steps",
		"insights_extended_trace_spans",
		"insights_metadata",
		"insights_events",
	}
	for _, obj := range expectedObjects {
		if !present[obj] {
			t.Errorf("expected ClickHouse object %q to exist after Migrate", obj)
		}
	}
	if present["run_steps"] || present["run_steps_mv"] {
		t.Errorf("run_steps / run_steps_mv should not exist (insights_steps reads run_step_attempts directly)")
	}

	// Insert sample data into run_trace_spans (triggering runs_mv) and events (triggering events_lookup_mv).
	now := time.Now().UTC().Truncate(time.Millisecond)
	nowMs := strconv.FormatInt(now.UnixMilli(), 10)
	accountID := uuid.New()
	envID := uuid.New()
	appID := uuid.New()
	fnID := uuid.New()
	runULID := ulid.MustNew(ulid.Timestamp(now), nil).String()
	eventULID := ulid.MustNew(ulid.Timestamp(now), nil).String()

	if err := h.Write.Exec(ctx, `
		INSERT INTO run_trace_spans (
			account_id, env_id, run_id, run_queued_at, app_id, function_id,
			trace_id, span_id, parent_span_id, name, start_time, end_time,
			attributes
		) VALUES (
			$1, $2, $3, $4, $5, $6,
			'trace-1', 'span-1', NULL, 'executor.run', $4, $4,
			$7
		)`,
		accountID, envID, runULID, now, appID, fnID,
		map[string]string{
			"_inngest.app.name":           "demo-app",
			"_inngest.function.slug":      "demo-app-fn",
			"_inngest.dynamic.status":     "COMPLETED",
			"_inngest.event.trigger.name": "app/test.event",
			"_inngest.event.ids":          `["` + eventULID + `"]`,
			"_inngest.started_at":         nowMs,
			"_inngest.ended_at":           nowMs,
		},
	); err != nil {
		t.Fatalf("inserting into run_trace_spans: %v", err)
	}

	if err := h.Write.Exec(ctx, `
		INSERT INTO events (
			internal_id, account_id, workspace_id, ingest_source, ingest_source_id,
			received_at, event_id, event_name, event_data, event_user_encrypted,
			event_v, event_ts, metadata
		) VALUES (
			$1, $2, $3, 'api', '',
			$4, 'evt-1', 'app/test.event', $5, '',
			'1', $4, $6
		)`,
		eventULID, accountID, envID, now.UnixMilli(), `{"ok":true}`, `{}`,
	); err != nil {
		t.Fatalf("inserting into events: %v", err)
	}

	lowerMs := now.Add(-time.Hour).UnixMilli()
	upperMs := now.Add(time.Hour).UnixMilli()
	lowerRunID := ulid.MustNew(ulid.Timestamp(now.Add(-time.Hour)), nil).String()
	upperRunID := ulid.MustNew(ulid.Timestamp(now.Add(time.Hour)), nil).String()

	// Verify inngest_insights (h.ReadOnly) CAN SELECT from insights_runs with bound parameters via SQL SECURITY DEFINER.
	var gotRunID, gotStatus, gotTrigger string
	if err := h.ReadOnly.QueryRow(
		ctx,
		`SELECT id, status, triggering_event_name
		 FROM insights_runs(
		   account_id = @account_id,
		   env_id = @env_id,
		   history_lower_bound = @history_lower_bound,
		   history_upper_bound = @history_upper_bound,
		   history_lower_bound_run_id = @history_lower_bound_run_id,
		   history_upper_bound_run_id = @history_upper_bound_run_id
		 )`,
		ch.Named("account_id", accountID.String()),
		ch.Named("env_id", envID.String()),
		ch.Named("history_lower_bound", lowerMs),
		ch.Named("history_upper_bound", upperMs),
		ch.Named("history_lower_bound_run_id", lowerRunID),
		ch.Named("history_upper_bound_run_id", upperRunID),
	).Scan(&gotRunID, &gotStatus, &gotTrigger); err != nil {
		t.Fatalf("inngest_insights SELECT from insights_runs failed: %v", err)
	}
	if gotRunID != runULID || gotStatus != "COMPLETED" || gotTrigger != "app/test.event" {
		t.Fatalf("unexpected insights_runs row: id=%q status=%q trigger=%q", gotRunID, gotStatus, gotTrigger)
	}

	// Verify inngest_insights CAN SELECT from all remaining parameterized views.
	for _, view := range []string{
		"insights_step_attempts",
		"insights_steps",
		"insights_extended_trace_spans",
		"insights_metadata",
	} {
		var cnt uint64
		if err := h.ReadOnly.QueryRow(
			ctx,
			`SELECT count() FROM `+view+`(
			   account_id = @account_id,
			   env_id = @env_id,
			   history_lower_bound = @history_lower_bound,
			   history_upper_bound = @history_upper_bound,
			   history_lower_bound_run_id = @history_lower_bound_run_id,
			   history_upper_bound_run_id = @history_upper_bound_run_id
			 )`,
			ch.Named("account_id", accountID.String()),
			ch.Named("env_id", envID.String()),
			ch.Named("history_lower_bound", lowerMs),
			ch.Named("history_upper_bound", upperMs),
			ch.Named("history_lower_bound_run_id", lowerRunID),
			ch.Named("history_upper_bound_run_id", upperRunID),
		).Scan(&cnt); err != nil {
			t.Fatalf("inngest_insights SELECT from %s failed: %v", view, err)
		}
	}

	// Verify inngest_insights CAN SELECT from insights_events with bound parameters.
	var gotEvtID, gotEvtName string
	if err := h.ReadOnly.QueryRow(
		ctx,
		`SELECT id, name
		 FROM insights_events(
		   account_id = @account_id,
		   env_id = @env_id,
		   history_lower_bound = @history_lower_bound,
		   history_upper_bound = @history_upper_bound
		 )`,
		ch.Named("account_id", accountID.String()),
		ch.Named("env_id", envID.String()),
		ch.Named("history_lower_bound", lowerMs),
		ch.Named("history_upper_bound", upperMs),
	).Scan(&gotEvtID, &gotEvtName); err != nil {
		t.Fatalf("inngest_insights SELECT from insights_events failed: %v", err)
	}
	if gotEvtID != "evt-1" || gotEvtName != "app/test.event" {
		t.Fatalf("unexpected insights_events row: id=%q name=%q", gotEvtID, gotEvtName)
	}

	// Verify inngest_insights CANNOT SELECT from ANY raw underlying table (RBAC view-only hardening).
	rawTables := []string{
		"run_trace_spans",
		"runs",
		"open_runs",
		"run_step_attempts",
		"run_extended_trace_spans",
		"event_runs_lookup",
		"run_metadata",
		"metadata",
		"events",
		"events_lookup",
	}
	for _, tbl := range rawTables {
		var cnt uint64
		if err := h.ReadOnly.QueryRow(ctx, "SELECT count() FROM "+tbl).Scan(&cnt); err == nil {
			t.Errorf("expected inngest_insights SELECT from raw table %q to be blocked by RBAC", tbl)
		}
	}

	// Verify inngest_insights is REJECTED on INSERT and DROP.
	if err := h.ReadOnly.Exec(ctx, `
		INSERT INTO events (
			internal_id, account_id, workspace_id, ingest_source, ingest_source_id,
			received_at, event_id, event_name, event_data, event_user_encrypted,
			event_v, event_ts, metadata
		) VALUES ('01J00000000000000000000000', $1, $2, '', '', 1, 'bad', 'bad', $3, '', '', 1, $3)
	`, accountID, envID, `{}`); err == nil {
		t.Fatal("expected inngest_insights INSERT into events to be rejected")
	}

	if err := h.ReadOnly.Exec(ctx, "DROP TABLE events"); err == nil {
		t.Fatal("expected inngest_insights DROP TABLE events to be rejected")
	}

	// Verify inngest_insights CANNOT bypass resource limits with 0.
	var one uint8
	if err := h.ReadOnly.QueryRow(ctx, "SELECT 1 SETTINGS max_execution_time = 0").Scan(&one); err == nil {
		t.Fatal("expected inngest_insights SETTINGS max_execution_time=0 to be rejected")
	}
	if err := h.ReadOnly.QueryRow(ctx, "SELECT 1 SETTINGS max_result_rows = 0").Scan(&one); err == nil {
		t.Fatal("expected inngest_insights SETTINGS max_result_rows=0 to be rejected")
	}

	// Verify h.ReadOnly is connected as inngest_insights and its grants cover
	// ONLY the 6 insights_* views (zero raw tables).
	var roUser string
	if err := h.ReadOnly.QueryRow(ctx, "SELECT currentUser()").Scan(&roUser); err != nil {
		t.Fatalf("SELECT currentUser() on h.ReadOnly: %v", err)
	}
	if roUser != "inngest_insights" {
		t.Fatalf("expected h.ReadOnly user to be inngest_insights, got %q", roUser)
	}

	insightsRows, err := h.ReadOnly.Query(ctx, "SHOW GRANTS")
	if err != nil {
		t.Fatalf("SHOW GRANTS on h.ReadOnly: %v", err)
	}
	var insightsGrants []string
	for insightsRows.Next() {
		var g string
		if err := insightsRows.Scan(&g); err != nil {
			t.Fatalf("scanning grant: %v", err)
		}
		insightsGrants = append(insightsGrants, g)
	}
	_ = insightsRows.Close()
	insightsJoined := strings.Join(insightsGrants, "\n")
	for _, view := range []string{"insights_runs", "insights_step_attempts", "insights_steps", "insights_extended_trace_spans", "insights_metadata", "insights_events"} {
		if !strings.Contains(insightsJoined, view) {
			t.Errorf("expected inngest_insights grants to include %q, got:\n%s", view, insightsJoined)
		}
	}
	for _, tbl := range rawTables {
		if strings.Contains(insightsJoined, "."+tbl+" ") || strings.Contains(insightsJoined, "."+tbl+"`") {
			t.Errorf("inngest_insights must not have grants on raw table %q, got:\n%s", tbl, insightsJoined)
		}
	}

	// Verify CancelQuery works without error on migrated handle.
	if err := h.CancelQuery(ctx, "nonexistent-insights-query"); err != nil {
		t.Fatalf("CancelQuery: %v", err)
	}
}

func TestMigrateSharedDatabaseSafetyGuard(t *testing.T) {
	requireClickHouse(t)

	ctx := context.Background()
	h, err := driver.Open(ctx, driver.Options{
		Mode:    driver.ModeSubprocess,
		Persist: false,
	})
	if err != nil {
		t.Fatalf("driver.Open: %v", err)
	}
	defer func() { _ = h.Close(ctx) }()

	// Seed an unrelated pre-existing table AND another application's generic
	// goose_db_version table (without Inngest's inngest_goose_db_version).
	if err := h.Write.Exec(ctx, "CREATE TABLE unrelated_app_data (id UInt64) ENGINE = MergeTree ORDER BY id"); err != nil {
		t.Fatalf("creating unrelated table: %v", err)
	}
	if err := h.Write.Exec(ctx, "CREATE TABLE goose_db_version (version_id Int64, is_applied UInt8, tstamp DateTime DEFAULT now()) ENGINE = MergeTree ORDER BY version_id"); err != nil {
		t.Fatalf("creating unrelated goose_db_version table: %v", err)
	}

	// Simulate a non-local (remote/cloud) handle targeting that existing database.
	remoteLike := &driver.Handle{
		Write:    h.Write,
		Read:     h.Read,
		ReadOnly: h.ReadOnly,
		SQLDB:    h.SQLDB,
		Database: h.Database,
		Mode:     driver.ModeRemote,
		Caps: driver.Capabilities{
			IsLocal: false,
		},
	}

	err = dbch.Migrate(ctx, remoteLike, dbch.MigrateOptions{})
	if err == nil {
		t.Fatalf("expected Migrate to refuse migrating a non-empty remote database without %s (even when generic goose_db_version exists)", dbch.MigrationTableName)
	}
	if !strings.Contains(err.Error(), dbch.MigrationTableName) {
		t.Fatalf("expected error mentioning %s, got: %v", dbch.MigrationTableName, err)
	}

	// Explicit AllowExistingDatabase bypasses the guard cleanly.
	if err := dbch.Migrate(ctx, remoteLike, dbch.MigrateOptions{AllowExistingDatabase: true}); err != nil {
		t.Fatalf("Migrate with AllowExistingDatabase=true failed: %v", err)
	}

	// Subsequent Migrate without AllowExistingDatabase now succeeds because inngest_goose_db_version exists.
	if err := dbch.Migrate(ctx, remoteLike, dbch.MigrateOptions{}); err != nil {
		t.Fatalf("subsequent Migrate after %s created failed: %v", dbch.MigrationTableName, err)
	}
}

func TestBaselineMigrationDeduplicationMetadataPrecisionAndOpenRunsForceMerge(t *testing.T) {
	requireClickHouse(t)

	ctx := context.Background()
	h, err := driver.Open(ctx, driver.Options{
		Mode:    driver.ModeSubprocess,
		Persist: false,
	})
	if err != nil {
		t.Fatalf("driver.Open: %v", err)
	}
	defer func() { _ = h.Close(ctx) }()

	if err := dbch.Migrate(ctx, h, dbch.MigrateOptions{}); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	// 1. Verify open_runs force-merge settings and non_replicated_deduplication_window on tables.
	var openRunsDDL string
	if err := h.Read.QueryRow(ctx, "SELECT create_table_query FROM system.tables WHERE database = currentDatabase() AND name = 'open_runs'").Scan(&openRunsDDL); err != nil {
		t.Fatalf("querying open_runs DDL: %v", err)
	}
	for _, want := range []string{
		"non_replicated_deduplication_window = 1000",
		"min_age_to_force_merge_seconds = 3600",
		"min_age_to_force_merge_on_partition_only = 0",
	} {
		if !strings.Contains(openRunsDDL, want) {
			t.Errorf("open_runs DDL missing %q:\n%s", want, openRunsDDL)
		}
	}

	// 2. Verify identical retried inserts into run_trace_spans deduplicate across
	// run_trace_spans, runs, and open_runs.
	accountID := uuid.New()
	envID := uuid.New()
	appID := uuid.New()
	fnID := uuid.New()
	now := time.Now().UTC().Truncate(time.Millisecond)
	runID := ulid.MustNew(ulid.Timestamp(now), nil).String()
	nowMs := strconv.FormatInt(now.UnixMilli(), 10)

	insertSpan := func() error {
		return h.Write.Exec(ctx, `
			INSERT INTO run_trace_spans (
				account_id, env_id, run_id, run_queued_at, app_id, function_id,
				trace_id, span_id, parent_span_id, name, start_time, end_time,
				attributes, input, output, error
			) VALUES (
				$1, $2, $3, $4, $5, $6,
				'trace-dedup-1', 'span-dedup-1', NULL, 'executor.run', $4, $4,
				map(
					'_inngest.app.name', 'dedup-app',
					'_inngest.function.slug', 'dedup-fn',
					'_inngest.dynamic.status', 'Completed',
					'_inngest.event.trigger.name', 'app/dedup',
					'_inngest.scheduled_at', $7,
					'_inngest.started_at', $7,
					'_inngest.ended_at', $7
				),
				'[]', NULL, NULL
			)
		`, accountID, envID, runID, now, appID, fnID, nowMs)
	}
	if err := insertSpan(); err != nil {
		t.Fatalf("first span insert: %v", err)
	}
	if err := insertSpan(); err != nil {
		t.Fatalf("retried span insert: %v", err)
	}

	var spanCount, runsCount, openRunsCount uint64
	if err := h.Read.QueryRow(ctx, "SELECT count() FROM run_trace_spans WHERE run_id = $1", runID).Scan(&spanCount); err != nil {
		t.Fatalf("counting run_trace_spans: %v", err)
	}
	if err := h.Read.QueryRow(ctx, "SELECT count() FROM runs WHERE run_id = $1", runID).Scan(&runsCount); err != nil {
		t.Fatalf("counting runs: %v", err)
	}
	if err := h.Read.QueryRow(ctx, "SELECT count() FROM open_runs WHERE run_id = $1", runID).Scan(&openRunsCount); err != nil {
		t.Fatalf("counting open_runs: %v", err)
	}
	if spanCount != 1 || runsCount != 1 || openRunsCount != 1 {
		t.Fatalf("expected deduplicated counts (1, 1, 1), got spans=%d runs=%d open_runs=%d", spanCount, runsCount, openRunsCount)
	}

	// 3. Verify metadata preserves microsecond precision so a newer emission
	// 1 µs later within the same millisecond beats a lexicographically larger older value.
	// Use PrepareBatch (native protocol, matching the production inserter) so
	// DateTime64(6) microseconds are transmitted intact.
	t1 := now.Add(1 * time.Microsecond)
	t2 := now.Add(2 * time.Microsecond)
	insertMeta := func(ts time.Time, values string) error {
		batch, err := h.Write.PrepareBatch(ctx, `
			INSERT INTO run_metadata (
				account_id, env_id, app_id, function_id, app_name, function_slug,
				run_id, run_queued_at, span_id, scope, kind, is_user, values, created_at
			)
		`)
		if err != nil {
			return err
		}
		if err := batch.Append(
			accountID, envID, appID, fnID, "dedup-app", "dedup-fn",
			runID, now, "span-meta-1", "run", "status_kind", true, values, ts,
		); err != nil {
			return err
		}
		return batch.Send()
	}
	if err := insertMeta(t1, `{"v":"zzz-old"}`); err != nil {
		t.Fatalf("inserting older metadata: %v", err)
	}
	if err := insertMeta(t2, `{"v":"aaa-new"}`); err != nil {
		t.Fatalf("inserting newer metadata: %v", err)
	}

	var winningVal string
	if err := h.Read.QueryRow(ctx, `
		SELECT user_metadata['status_kind'].values
		FROM metadata FINAL
		WHERE account_id = $1 AND env_id = $2 AND run_id = $3
	`, accountID, envID, runID).Scan(&winningVal); err != nil {
		t.Fatalf("querying folded metadata: %v", err)
	}
	if winningVal != `{"v":"aaa-new"}` {
		t.Fatalf("expected newer microsecond metadata to win, got %q", winningVal)
	}

	// 4. Verify insights_steps keeps retrying (Errored) steps visible and picks
	// the latest attempt once a subsequent attempt completes.
	stepRunID := ulid.MustNew(ulid.Timestamp(now), nil).String()
	insertStep := func(spanID, stepID string, attempt int, status string) error {
		return h.Write.Exec(ctx, `
			INSERT INTO run_trace_spans (
				account_id, env_id, run_id, run_queued_at, app_id, function_id,
				trace_id, span_id, parent_span_id, name, start_time, end_time,
				attributes, input, output, error
			) VALUES (
				$1, $2, $3, $4, $5, $6,
				'trace-step-1', $7, NULL, 'executor.step', $4, $4,
				map(
					'_inngest.app.name', 'dedup-app',
					'_inngest.function.slug', 'dedup-fn',
					'_inngest.step.id', $8,
					'_inngest.step.userland.id', $8,
					'_inngest.step.userland.index', '0',
					'_inngest.step.name', $8,
					'_inngest.step.type', 'Run',
					'_inngest.step.attempt', $9,
					'_inngest.dynamic.status', $10
				),
				NULL, NULL, NULL
			)
		`, accountID, envID, stepRunID, now, appID, fnID, spanID, stepID, strconv.Itoa(attempt), status)
	}
	if err := insertStep("sp-retry-0", "retrying-step", 0, "Errored"); err != nil {
		t.Fatalf("inserting retrying step attempt 0: %v", err)
	}
	if err := insertStep("sp-done-0", "completed-after-retry", 0, "Errored"); err != nil {
		t.Fatalf("inserting completed-after-retry attempt 0: %v", err)
	}
	if err := insertStep("sp-done-1", "completed-after-retry", 1, "Completed"); err != nil {
		t.Fatalf("inserting completed-after-retry attempt 1: %v", err)
	}

	lowerMs := now.Add(-time.Hour).UnixMilli()
	upperMs := now.Add(time.Hour).UnixMilli()
	lowerRunID := ulid.MustNew(ulid.Timestamp(now.Add(-time.Hour)), nil).String()
	upperRunID := ulid.MustNew(ulid.Timestamp(now.Add(time.Hour)), nil).String()

	rows, err := h.ReadOnly.Query(ctx, `
		SELECT id, attempt, status
		FROM insights_steps(
			account_id = @account_id,
			env_id = @env_id,
			history_lower_bound = @history_lower_bound,
			history_upper_bound = @history_upper_bound,
			history_lower_bound_run_id = @history_lower_bound_run_id,
			history_upper_bound_run_id = @history_upper_bound_run_id
		)
		WHERE run_id = @run_id
		ORDER BY id ASC
	`,
		ch.Named("account_id", accountID.String()),
		ch.Named("env_id", envID.String()),
		ch.Named("history_lower_bound", lowerMs),
		ch.Named("history_upper_bound", upperMs),
		ch.Named("history_lower_bound_run_id", lowerRunID),
		ch.Named("history_upper_bound_run_id", upperRunID),
		ch.Named("run_id", stepRunID),
	)
	if err != nil {
		t.Fatalf("querying insights_steps: %v", err)
	}
	type stepRow struct {
		id      string
		attempt uint8
		status  string
	}
	var gotSteps []stepRow
	for rows.Next() {
		var r stepRow
		if err := rows.Scan(&r.id, &r.attempt, &r.status); err != nil {
			t.Fatalf("scanning insights_steps: %v", err)
		}
		gotSteps = append(gotSteps, r)
	}
	_ = rows.Close()
	if len(gotSteps) != 2 ||
		gotSteps[0] != (stepRow{id: "completed-after-retry", attempt: 1, status: "Completed"}) ||
		gotSteps[1] != (stepRow{id: "retrying-step", attempt: 0, status: "Errored"}) {
		t.Fatalf("unexpected insights_steps rows: %+v", gotSteps)
	}

	// 5. Verify events_lookup_mv skips invalid non-ULID internal_id without failing
	// the batch for valid rows.
	validULID := ulid.MustNew(ulid.Timestamp(now), nil).String()
	if err := h.Write.Exec(ctx, `
		INSERT INTO events (
			internal_id, account_id, workspace_id, ingest_source, ingest_source_id,
			received_at, event_id, event_name, event_data, event_user_encrypted,
			event_v, event_ts, metadata
		) VALUES
			($1, $2, $3, '', '', $4, 'evt-valid', 'app/valid', '{}', '', '', $4, '{}'),
			('not-a-ulid', $2, $3, '', '', $4, 'evt-bad', 'app/bad', '{}', '', '', $4, '{}')
	`, validULID, accountID, envID, now.UnixMilli()); err != nil {
		t.Fatalf("inserting mixed ULID/non-ULID events batch: %v", err)
	}
	var lookupCount uint64
	if err := h.Read.QueryRow(ctx, "SELECT count() FROM events_lookup WHERE internal_id = $1", validULID).Scan(&lookupCount); err != nil {
		t.Fatalf("counting events_lookup: %v", err)
	}
	if lookupCount != 1 {
		t.Fatalf("expected valid ULID in events_lookup, got count=%d", lookupCount)
	}
}
