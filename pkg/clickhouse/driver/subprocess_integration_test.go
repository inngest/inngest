package driver

import (
	"context"
	"encoding/xml"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
)

func requireLocalClickHouse(t *testing.T) string {
	t.Helper()
	bin, err := exec.LookPath("clickhouse")
	if err != nil {
		t.Skip("local clickhouse binary not found in PATH")
	}
	return bin
}

func TestSubprocessLifecycleEphemeral(t *testing.T) {
	requireLocalClickHouse(t)

	ctx := context.Background()
	start := time.Now()
	h, err := Open(ctx, Options{
		Mode:    ModeAuto,
		Persist: false,
	})
	if err != nil {
		t.Fatalf("Open(ephemeral subprocess): %v", err)
	}
	startupDur := time.Since(start)
	t.Logf("ClickHouse subprocess started in %s (tcp=%s, http=%s, dir=%s)", startupDur, h.TCPAddr, h.HTTPAddr, h.DataDir)

	if h.Mode != ModeSubprocess {
		t.Fatalf("Mode = %v, want ModeSubprocess", h.Mode)
	}
	if h.Database != "inngest" {
		t.Fatalf("Database = %q, want inngest", h.Database)
	}
	if !h.Caps.IsLocal {
		t.Fatalf("unexpected Caps: %+v", h.Caps)
	}
	if !h.Alive() {
		t.Fatal("expected Alive() to be true while subprocess is running")
	}

	if err := h.Write.Ping(ctx); err != nil {
		t.Fatalf("Write.Ping: %v", err)
	}
	if err := h.Read.Ping(ctx); err != nil {
		t.Fatalf("Read.Ping: %v", err)
	}
	if err := h.ReadOnly.Ping(ctx); err != nil {
		t.Fatalf("ReadOnly.Ping: %v", err)
	}
	if err := h.SQLDB.PingContext(ctx); err != nil {
		t.Fatalf("SQLDB.PingContext: %v", err)
	}

	// Verify heavy system log tables are disabled.
	rows, err := h.Read.Query(ctx, "SELECT name FROM system.tables WHERE database = 'system' AND name IN ('query_log', 'query_thread_log', 'trace_log', 'metric_log', 'asynchronous_metric_log', 'processors_profile_log', 'part_log', 'text_log', 'crash_log', 'session_log', 'opentelemetry_span_log')")
	if err != nil {
		t.Fatalf("querying system.tables: %v", err)
	}
	var enabledLogs []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scanning system.tables: %v", err)
		}
		enabledLogs = append(enabledLogs, name)
	}
	_ = rows.Close()
	if len(enabledLogs) > 0 {
		t.Fatalf("expected heavy system logs disabled, but found: %v", enabledLogs)
	}

	// Verify json_type_escape_dots_in_keys is enabled on both Read and ReadOnly.
	var readEscapeDots, roEscapeDots string
	if err := h.Read.QueryRow(ctx, "SELECT value FROM system.settings WHERE name = 'json_type_escape_dots_in_keys'").Scan(&readEscapeDots); err != nil {
		t.Fatalf("checking Read json_type_escape_dots_in_keys: %v", err)
	}
	if readEscapeDots != "1" {
		t.Fatalf("Read json_type_escape_dots_in_keys = %q, want 1", readEscapeDots)
	}
	if err := h.ReadOnly.QueryRow(ctx, "SELECT value FROM system.settings WHERE name = 'json_type_escape_dots_in_keys'").Scan(&roEscapeDots); err != nil {
		t.Fatalf("checking ReadOnly json_type_escape_dots_in_keys: %v", err)
	}
	if roEscapeDots != "1" {
		t.Fatalf("ReadOnly json_type_escape_dots_in_keys = %q, want 1", roEscapeDots)
	}

	// Verify server timezone is pinned to UTC (independent of host TZ).
	var tz string
	if err := h.Read.QueryRow(ctx, "SELECT timezone()").Scan(&tz); err != nil {
		t.Fatalf("checking server timezone(): %v", err)
	}
	if tz != "UTC" {
		t.Fatalf("server timezone() = %q, want UTC", tz)
	}

	// Verify inngest_readonly constraints reject bypassing limits with 0 or
	// raising them past the configured ceiling, while permitting normal
	// Insights settings (>= 1 and <= max). Note: ClickHouse resolves
	// max_threads = 0 to 'auto' (host CPU count), which is legitimately within
	// [1, 4] on <=4-core hosts, so we verify the ceiling with max_threads = 5.
	var one uint8
	for _, setting := range []string{
		"max_execution_time = 0",
		"max_execution_time = 999",
		"max_result_rows = 0",
		"max_rows_to_read = 0",
		"max_bytes_to_read = 0",
		"max_threads = 5",
	} {
		if err := h.ReadOnly.QueryRow(ctx, "SELECT 1 SETTINGS "+setting).Scan(&one); err == nil {
			t.Fatalf("expected SETTINGS %s to be rejected on inngest_readonly", setting)
		}
	}
	insightsCtx := clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{
		"readonly":                             "2",
		"max_execution_time":                   30,
		"max_memory_usage":                     512 << 20,
		"max_result_rows":                      10_000,
		"max_result_bytes":                     32 << 20,
		"result_overflow_mode":                 "throw",
		"allow_suspicious_types_in_order_by":   "1",
		"allow_suspicious_types_in_group_by":   "1",
		"use_skip_indexes_if_final":            "1",
		"use_skip_indexes_if_final_exact_mode": "1",
		"enable_analyzer":                      "1",
	}))
	if err := h.ReadOnly.QueryRow(insightsCtx, "SELECT 1").Scan(&one); err != nil {
		t.Fatalf("expected normal Insights settings to succeed on inngest_readonly: %v", err)
	}

	// Verify CancelQuery works for a non-existent query_id and for a running query.
	if err := h.CancelQuery(ctx, "no-such-query-id"); err != nil {
		t.Fatalf("CancelQuery(non-existent): %v", err)
	}

	qid := fmt.Sprintf("test-cancel-%d", time.Now().UnixNano())
	queryDone := make(chan error, 1)
	go func() {
		qctx := clickhouse.Context(ctx, clickhouse.WithQueryID(qid))
		var dummy uint8
		queryDone <- h.Read.QueryRow(qctx, "SELECT sleep(3)").Scan(&dummy)
	}()

	// Wait briefly until the query appears in system.processes, then cancel it.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var count uint64
		if err := h.Write.QueryRow(ctx, "SELECT count() FROM system.processes WHERE query_id = {id:String}", clickhouse.Named("id", qid)).Scan(&count); err == nil && count > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := h.CancelQuery(ctx, qid); err != nil {
		t.Fatalf("CancelQuery(active): %v", err)
	}
	select {
	case err := <-queryDone:
		if err == nil {
			t.Fatal("expected cancelled query to return an error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for cancelled query to return")
	}

	dataDir := h.DataDir
	if err := h.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Idempotent second Close.
	if err := h.Close(ctx); err != nil {
		t.Fatalf("second Close: %v", err)
	}

	if _, err := os.Stat(dataDir); !os.IsNotExist(err) {
		t.Fatalf("expected ephemeral data dir %q to be deleted on Close, stat err=%v", dataDir, err)
	}
}

func TestSubprocessPersistenceAcrossRestart(t *testing.T) {
	requireLocalClickHouse(t)

	ctx := context.Background()
	stateDir := t.TempDir()

	h1, err := Open(ctx, Options{
		Mode:     ModeSubprocess,
		StateDir: stateDir,
		Persist:  true,
	})
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	wantDir := filepath.Join(stateDir, "clickhouse")
	if h1.DataDir != wantDir {
		_ = h1.Close(ctx)
		t.Fatalf("DataDir = %q, want %q", h1.DataDir, wantDir)
	}

	if err := h1.Write.Exec(ctx, "CREATE TABLE persist_test (id UInt64, val String) ENGINE = MergeTree ORDER BY id"); err != nil {
		_ = h1.Close(ctx)
		t.Fatalf("CREATE TABLE: %v", err)
	}
	if err := h1.Write.Exec(ctx, "INSERT INTO persist_test VALUES (1, 'hello-clickhouse')"); err != nil {
		_ = h1.Close(ctx)
		t.Fatalf("INSERT: %v", err)
	}

	// While h1 is running on persistent stateDir, a second Open must fail
	// immediately due to the exclusive data-dir lock without clobbering h1.
	if hDup, err := Open(ctx, Options{
		Mode:     ModeSubprocess,
		StateDir: stateDir,
		Persist:  true,
	}); err == nil {
		_ = hDup.Close(ctx)
		_ = h1.Close(ctx)
		t.Fatal("expected concurrent Open on locked persistent StateDir to fail")
	}

	if err := h1.Close(ctx); err != nil {
		t.Fatalf("first Close: %v", err)
	}

	if _, err := os.Stat(wantDir); err != nil {
		t.Fatalf("expected persistent data dir %q to remain after Close: %v", wantDir, err)
	}

	h2, err := Open(ctx, Options{
		Mode:     ModeSubprocess,
		StateDir: stateDir,
		Persist:  true,
	})
	if err != nil {
		t.Fatalf("second Open: %v", err)
	}
	defer func() { _ = h2.Close(ctx) }()

	var got string
	if err := h2.Read.QueryRow(ctx, "SELECT val FROM persist_test WHERE id = 1").Scan(&got); err != nil {
		t.Fatalf("SELECT after restart: %v", err)
	}
	if got != "hello-clickhouse" {
		t.Fatalf("got %q after restart, want %q", got, "hello-clickhouse")
	}
}

func TestRemoteModeAgainstSubprocess(t *testing.T) {
	requireLocalClickHouse(t)

	ctx := context.Background()
	sub, err := Open(ctx, Options{
		Mode:    ModeSubprocess,
		Persist: false,
	})
	if err != nil {
		t.Fatalf("Open subprocess: %v", err)
	}
	defer func() { _ = sub.Close(ctx) }()

	if err := sub.Write.Exec(ctx, "CREATE TABLE remote_test (x UInt64) ENGINE = MergeTree ORDER BY x"); err != nil {
		t.Fatalf("CREATE TABLE: %v", err)
	}
	if err := sub.Write.Exec(ctx, "INSERT INTO remote_test VALUES (7)"); err != nil {
		t.Fatalf("INSERT: %v", err)
	}

	// Read the bootstrap admin password from the per-start runtime config dir
	// so we can exercise live ModeRemote DSN connections (both with and without
	// explicit ReadOnlyDSN).
	usersBytes, err := os.ReadFile(filepath.Join(sub.ConfigDir, "users.xml"))
	if err != nil {
		t.Fatalf("reading users.xml: %v", err)
	}
	var parsedUsers struct {
		Users struct {
			Default struct {
				Password string `xml:"password"`
			} `xml:"default"`
		} `xml:"users"`
	}
	if err := xml.Unmarshal(usersBytes, &parsedUsers); err != nil {
		t.Fatalf("parsing users.xml: %v", err)
	}

	remoteDSN := fmt.Sprintf("clickhouse://default:%s@%s/inngest", parsedUsers.Users.Default.Password, sub.TCPAddr)
	remoteH, err := Open(ctx, Options{
		Mode: ModeAuto,
		DSN:  remoteDSN,
	})
	if err != nil {
		t.Fatalf("Open(ModeRemote): %v", err)
	}
	defer func() { _ = remoteH.Close(ctx) }()

	if remoteH.Mode != ModeRemote {
		t.Fatalf("Mode = %v, want ModeRemote", remoteH.Mode)
	}
	if remoteH.Caps.IsLocal {
		t.Fatalf("unexpected remote Caps: %+v", remoteH.Caps)
	}
	// Without an explicit ReadOnlyDSN, ReadOnly must remain nil so remote
	// Insights never silently runs under primary RW credentials.
	if remoteH.ReadOnly != nil {
		t.Fatal("expected remoteH.ReadOnly to be nil when ReadOnlyDSN is omitted")
	}

	var got uint64
	if err := remoteH.Read.QueryRow(ctx, "SELECT x FROM remote_test").Scan(&got); err != nil {
		t.Fatalf("remote Read SELECT: %v", err)
	}
	if got != 7 {
		t.Fatalf("remote Read SELECT = %d, want 7", got)
	}

	// With an explicit ReadOnlyDSN, ReadOnly connects with readonly=2 settings
	// and rejects writes.
	const roUserPass = "explicit-ro-test-pass-123"
	if err := remoteH.Write.Exec(ctx, fmt.Sprintf("CREATE USER IF NOT EXISTS test_ro IDENTIFIED WITH sha256_password BY '%s' SETTINGS PROFILE 'readonly'", roUserPass)); err != nil {
		t.Fatalf("CREATE USER test_ro: %v", err)
	}
	if err := remoteH.Write.Exec(ctx, "GRANT SELECT ON inngest.remote_test TO test_ro"); err != nil {
		t.Fatalf("GRANT SELECT TO test_ro: %v", err)
	}
	roDSN := fmt.Sprintf("clickhouse://test_ro:%s@%s/inngest", roUserPass, sub.TCPAddr)
	remoteWithRO, err := Open(ctx, Options{
		Mode:        ModeRemote,
		DSN:         remoteDSN,
		ReadOnlyDSN: roDSN,
	})
	if err != nil {
		t.Fatalf("Open(ModeRemote + ReadOnlyDSN): %v", err)
	}
	defer func() { _ = remoteWithRO.Close(ctx) }()
	if remoteWithRO.ReadOnly == nil {
		t.Fatal("expected remoteWithRO.ReadOnly to be non-nil when ReadOnlyDSN is provided")
	}
	if err := remoteWithRO.ReadOnly.QueryRow(ctx, "SELECT x FROM remote_test").Scan(&got); err != nil {
		t.Fatalf("remote ReadOnly SELECT: %v", err)
	}
	if got != 7 {
		t.Fatalf("remote ReadOnly SELECT = %d, want 7", got)
	}
	if err := remoteWithRO.ReadOnly.Exec(ctx, "INSERT INTO remote_test VALUES (8)"); err == nil {
		t.Fatal("expected remote ReadOnly INSERT to be rejected")
	}

	// Verify ReadOnlyDSN is pinged at open time and bad password fails without leaking secret.
	const badROPass = "super-secret-wrong-ro-pass"
	_, err = Open(ctx, Options{
		Mode:           ModeRemote,
		DSN:            remoteDSN,
		ReadOnlyDSN:    fmt.Sprintf("clickhouse://inngest_readonly:%s@%s/inngest", badROPass, sub.TCPAddr),
		StartupTimeout: 5 * time.Second,
	})
	if err == nil {
		t.Fatal("expected error when ReadOnlyDSN has wrong credentials")
	}
	if strings.Contains(err.Error(), badROPass) {
		t.Fatalf("ReadOnlyDSN error leaked password: %v", err)
	}

	// Unreachable remote DSN fails cleanly.
	_, err = Open(ctx, Options{
		Mode:           ModeAuto,
		DSN:            "clickhouse://127.0.0.1:1/inngest",
		StartupTimeout: 500 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("expected error connecting to closed port")
	}
}

func TestSubprocessIgnoresPlantedConfigDAndUsersD(t *testing.T) {
	requireLocalClickHouse(t)

	stateDir := t.TempDir()
	chDir := filepath.Join(stateDir, "clickhouse")
	if err := os.MkdirAll(filepath.Join(chDir, "config.d"), 0o750); err != nil {
		t.Fatalf("creating planted config.d: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(chDir, "users.d"), 0o750); err != nil {
		t.Fatalf("creating planted users.d: %v", err)
	}
	// Plant an invalid XML / port override in config.d and a passwordless user
	// in users.d inside the persistent data dir. Because config.xml and
	// users.xml are written to a fresh per-start temp dir outside dataDir,
	// ClickHouse must ignore both planted directories completely.
	if err := os.WriteFile(filepath.Join(chDir, "config.d", "planted.xml"), []byte("<clickhouse><tcp_port>19222</tcp_port></clickhouse>"), 0o600); err != nil {
		t.Fatalf("writing planted config.d: %v", err)
	}
	if err := os.WriteFile(filepath.Join(chDir, "users.d", "planted.xml"), []byte("<clickhouse><users><attacker><password></password><networks><ip>::/0</ip></networks><profile>default</profile><quota>default</quota><access_management>1</access_management></attacker></users></clickhouse>"), 0o600); err != nil {
		t.Fatalf("writing planted users.d: %v", err)
	}

	ctx := context.Background()
	h, err := Open(ctx, Options{
		Mode:     ModeSubprocess,
		Persist:  true,
		StateDir: stateDir,
	})
	if err != nil {
		t.Fatalf("Open with planted config.d/users.d failed: %v", err)
	}
	defer func() { _ = h.Close(ctx) }()

	// Verify the planted attacker user was NOT loaded by attempting to
	// authenticate as 'attacker' with an empty password (which succeeds if
	// planted users.d was merged).
	attackerConn, err := clickhouse.Open(&clickhouse.Options{
		Addr: []string{h.TCPAddr},
		Auth: clickhouse.Auth{
			Database: h.Database,
			Username: "attacker",
			Password: "",
		},
		DialTimeout: 2 * time.Second,
	})
	if err == nil {
		defer func() { _ = attackerConn.Close() }()
		if pingErr := attackerConn.Ping(ctx); pingErr == nil {
			t.Fatal("planted users.d user 'attacker' authenticated into ClickHouse")
		}
	}
	// Verify config.xml/users.xml were NOT written into persistent dataDir.
	for _, name := range []string{"config.xml", "users.xml"} {
		if _, err := os.Stat(filepath.Join(chDir, name)); !os.IsNotExist(err) {
			t.Fatalf("expected %s to live outside persistent dataDir, stat err=%v", name, err)
		}
	}
}

func TestSubprocessIsolatesSQLAccessAndRestoresInsightsGrantsOnRestart(t *testing.T) {
	requireLocalClickHouse(t)

	stateDir := t.TempDir()
	chDir := filepath.Join(stateDir, "clickhouse")
	// Plant a SQL access-control directory inside persistent dataDir before start.
	plantedAccess := filepath.Join(chDir, "access")
	if err := os.MkdirAll(plantedAccess, 0o750); err != nil {
		t.Fatalf("creating planted access dir: %v", err)
	}
	const fakeUUID = "11111111-1111-1111-1111-111111111111"
	if err := os.WriteFile(filepath.Join(plantedAccess, fakeUUID+".sql"), []byte("ATTACH USER planted_sql_attacker IDENTIFIED WITH no_password;\n"), 0o600); err != nil {
		t.Fatalf("writing planted access sql: %v", err)
	}
	if err := os.WriteFile(filepath.Join(plantedAccess, "users.list"), []byte("planted_sql_attacker\t"+fakeUUID+"\n"), 0o600); err != nil {
		t.Fatalf("writing planted users.list: %v", err)
	}

	ctx := context.Background()
	h1, err := Open(ctx, Options{
		Mode:     ModeSubprocess,
		Persist:  true,
		StateDir: stateDir,
	})
	if err != nil {
		t.Fatalf("first Open failed: %v", err)
	}

	// Verify ClickHouse did NOT load the planted SQL user from dataDir/access
	// by attempting passwordless login as planted_sql_attacker, and confirm SQL
	// access entities are stored inside h1.ConfigDir/access instead.
	attackerConn, err := clickhouse.Open(&clickhouse.Options{
		Addr: []string{h1.TCPAddr},
		Auth: clickhouse.Auth{
			Database: h1.Database,
			Username: "planted_sql_attacker",
			Password: "",
		},
		DialTimeout: 2 * time.Second,
	})
	if err == nil {
		defer func() { _ = attackerConn.Close() }()
		if pingErr := attackerConn.Ping(ctx); pingErr == nil {
			_ = h1.Close(ctx)
			t.Fatal("planted persistent SQL access user authenticated into ClickHouse")
		}
	}
	if entries, err := os.ReadDir(filepath.Join(h1.ConfigDir, "access")); err != nil || len(entries) == 0 {
		_ = h1.Close(ctx)
		t.Fatalf("expected SQL access entities inside isolated ConfigDir/access, entries=%d err=%v", len(entries), err)
	}

	// Create a base table and a SQL SECURITY DEFINER insights_* view, plus a
	// rogue SQL user during session 1, then close and restart.
	if err := h1.Write.Exec(ctx, "CREATE TABLE raw_secret (v UInt64) ENGINE = MergeTree ORDER BY v"); err != nil {
		_ = h1.Close(ctx)
		t.Fatalf("creating raw_secret: %v", err)
	}
	if err := h1.Write.Exec(ctx, "INSERT INTO raw_secret VALUES (42)"); err != nil {
		_ = h1.Close(ctx)
		t.Fatalf("inserting raw_secret: %v", err)
	}
	if err := h1.Write.Exec(ctx, "CREATE VIEW insights_demo SQL SECURITY DEFINER AS SELECT v FROM raw_secret"); err != nil {
		_ = h1.Close(ctx)
		t.Fatalf("creating insights_demo view: %v", err)
	}
	if err := h1.Write.Exec(ctx, "GRANT SELECT ON insights_demo TO inngest_insights"); err != nil {
		_ = h1.Close(ctx)
		t.Fatalf("granting insights_demo: %v", err)
	}
	if err := h1.Close(ctx); err != nil {
		t.Fatalf("closing first handle: %v", err)
	}

	// Restart against the same persistent stateDir without re-running migrations.
	h2, err := Open(ctx, Options{
		Mode:     ModeSubprocess,
		Persist:  true,
		StateDir: stateDir,
	})
	if err != nil {
		t.Fatalf("second Open failed: %v", err)
	}
	defer func() { _ = h2.Close(ctx) }()

	// inngest_insights must still be able to read insights_demo after restart.
	var got uint64
	if err := h2.ReadOnly.QueryRow(ctx, "SELECT v FROM insights_demo").Scan(&got); err != nil {
		t.Fatalf("inngest_insights failed to query insights_demo after restart: %v", err)
	}
	if got != 42 {
		t.Fatalf("insights_demo returned %d, want 42", got)
	}
	// And inngest_insights must remain denied on the raw underlying table.
	var rawVal uint64
	if err := h2.ReadOnly.QueryRow(ctx, "SELECT v FROM raw_secret").Scan(&rawVal); err == nil {
		t.Fatal("inngest_insights unexpectedly permitted to query raw_secret after restart")
	}
}

func TestRemoteHandleAliveFalseAfterClose(t *testing.T) {
	requireLocalClickHouse(t)

	ctx := context.Background()
	sub, err := Open(ctx, Options{Mode: ModeSubprocess, Persist: false})
	if err != nil {
		t.Fatalf("Open subprocess: %v", err)
	}
	defer func() { _ = sub.Close(ctx) }()

	remote, err := Open(ctx, Options{
		Mode:     ModeRemote,
		DSN:      fmt.Sprintf("clickhouse://%s/%s", sub.TCPAddr, sub.Database),
		Database: sub.Database,
	})
	// Note: subprocess requires auth; use a lightweight synthetic Handle check
	// if auth fails, or test Handle.Alive/Close directly on the subprocess conn.
	if err == nil {
		if !remote.Alive() {
			t.Fatal("expected remote handle to be Alive before Close")
		}
		if err := remote.Close(ctx); err != nil {
			t.Fatalf("remote.Close: %v", err)
		}
		if remote.Alive() {
			t.Fatal("expected remote handle Alive() to return false after Close")
		}
		return
	}

	h := &Handle{Write: sub.Write, Mode: ModeRemote}
	if !h.Alive() {
		t.Fatal("expected remote handle to be Alive before Close")
	}
	if err := h.Close(ctx); err != nil {
		t.Fatalf("Handle.Close: %v", err)
	}
	if h.Alive() {
		t.Fatal("expected remote handle Alive() to return false after Close")
	}
}
