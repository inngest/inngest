package devserver

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"
	apiv2 "github.com/inngest/inngest/pkg/api/v2"
	chdashboards "github.com/inngest/inngest/pkg/clickhouse/dashboards"
	chdriver "github.com/inngest/inngest/pkg/clickhouse/driver"
	chinsights "github.com/inngest/inngest/pkg/clickhouse/insights"
	chquery "github.com/inngest/inngest/pkg/clickhouse/query"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/coreapi/graph/models"
	"github.com/inngest/inngest/pkg/coreapi/graph/resolvers"
	"github.com/inngest/inngest/pkg/cqrs"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/execution"
	"github.com/inngest/inngest/pkg/execution/queue"
	statev1 "github.com/inngest/inngest/pkg/execution/state"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	apiv2pb "github.com/inngest/inngest/proto/gen/api/v2"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type fakeClickHouseFunctionsCQRS struct {
	cqrs.Manager
	fns []*cqrs.Function
}

func (f *fakeClickHouseFunctionsCQRS) GetFunctions(context.Context) ([]*cqrs.Function, error) {
	return f.fns, nil
}

func TestClickHouseValidateFlags(t *testing.T) {
	tests := []struct {
		name    string
		opts    StartOpts
		wantErr string
	}{
		{
			name: "neither enabled",
			opts: StartOpts{},
		},
		{
			name: "duckdb only",
			opts: StartOpts{EnableDuckDB: true},
		},
		{
			name: "clickhouse only with defaults",
			opts: StartOpts{EnableClickHouse: true},
		},
		{
			name: "clickhouse with all valid options",
			opts: StartOpts{
				EnableClickHouse:      true,
				EnableClickHouseReads: true,
				ClickHouseMode:        "subprocess",
			},
		},
		{
			name: "clickhouse remote mode",
			opts: StartOpts{
				EnableClickHouse: true,
				ClickHouseMode:   "remote",
				ClickHouseDSN:    "clickhouse://localhost:9000/inngest",
			},
		},
		{
			name: "clickhouse cloud mode",
			opts: StartOpts{
				EnableClickHouse: true,
				ClickHouseMode:   "cloud",
				ClickHouseDSN:    "clickhouses://default:pass@svc.us-east-1.aws.clickhouse.cloud:9440/inngest",
			},
		},
		{
			name:    "mutual exclusion with duckdb",
			opts:    StartOpts{EnableDuckDB: true, EnableClickHouse: true},
			wantErr: "--duckdb and --clickhouse cannot be enabled at the same time",
		},
		{
			name:    "clickhouse-reads without clickhouse",
			opts:    StartOpts{EnableClickHouseReads: true},
			wantErr: "--clickhouse-reads requires --clickhouse",
		},
		{
			name:    "remote mode without dsn",
			opts:    StartOpts{EnableClickHouse: true, ClickHouseMode: "remote"},
			wantErr: "--clickhouse-mode=remote requires --clickhouse-dsn",
		},
		{
			name:    "cloud mode without dsn",
			opts:    StartOpts{EnableClickHouse: true, ClickHouseMode: "cloud"},
			wantErr: "--clickhouse-mode=cloud requires --clickhouse-dsn",
		},
		{
			name:    "subprocess mode with dsn",
			opts:    StartOpts{EnableClickHouse: true, ClickHouseMode: "subprocess", ClickHouseDSN: "clickhouse://localhost:9000/inngest"},
			wantErr: "--clickhouse-mode=subprocess cannot be combined with --clickhouse-dsn",
		},
		{
			name:    "subprocess mode with readonly dsn",
			opts:    StartOpts{EnableClickHouse: true, ClickHouseMode: "subprocess", ClickHouseReadOnlyDSN: "clickhouse://ro@localhost:9000/inngest"},
			wantErr: "--clickhouse-mode=subprocess cannot be combined with --clickhouse-readonly-dsn",
		},
		{
			name:    "auto mode with readonly dsn but no primary dsn",
			opts:    StartOpts{EnableClickHouse: true, ClickHouseReadOnlyDSN: "clickhouse://ro@localhost:9000/inngest"},
			wantErr: "--clickhouse-readonly-dsn requires --clickhouse-dsn",
		},
		{
			name:    "invalid mode",
			opts:    StartOpts{EnableClickHouse: true, ClickHouseMode: "bogus"},
			wantErr: "invalid mode",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateClickHouseFlags(tt.opts)
			if tt.wantErr != "" {
				require.Error(t, err)
				require.ErrorContains(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestClickHouseConnLimit(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name, value string
		want        int
	}{
		{"unset", "", 9},
		{"set", "4", 4},
		{"one", "1", 1},
		{"zero", "0", 9},
		{"negative", "-3", 9},
		{"not a number", "abc", 9},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("INNGEST_TEST_CLICKHOUSE_CONNS", c.value)
			require.Equal(t, c.want, clickHouseConnLimit(ctx, "INNGEST_TEST_CLICKHOUSE_CONNS", 9))
		})
	}
}

func TestClickHouseMaxMemoryEnv(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name, value string
		want        uint64
	}{
		{"unset", "", 0},
		{"valid", "2147483648", 2 << 30},
		{"zero", "0", 0},
		{"negative", "-1", 0},
		{"invalid", "2GiB", 0},
	} {
		t.Run("bytes/"+c.name, func(t *testing.T) {
			t.Setenv("INNGEST_TEST_CH_MEM_BYTES", c.value)
			require.Equal(t, c.want, clickHouseMaxMemoryBytes(ctx, "INNGEST_TEST_CH_MEM_BYTES"))
		})
	}
	for _, c := range []struct {
		name, value string
		want        float64
	}{
		{"unset", "", 0},
		{"valid", "0.25", 0.25},
		{"one", "1", 1},
		{"zero", "0", 0},
		{"gt_one", "1.5", 0},
		{"negative", "-0.5", 0},
		{"nan", "NaN", 0},
		{"invalid", "half", 0},
	} {
		t.Run("ratio/"+c.name, func(t *testing.T) {
			t.Setenv("INNGEST_TEST_CH_MEM_RATIO", c.value)
			require.Equal(t, c.want, clickHouseMaxMemoryRatio(ctx, "INNGEST_TEST_CH_MEM_RATIO"))
		})
	}
}

func TestClickHouseSetupDisabledAndBestEffortFailure(t *testing.T) {
	ctx := context.Background()

	t.Run("disabled returns nil without touching disk", func(t *testing.T) {
		stateDir := t.TempDir()
		l, h := setupClickHouseDualWrite(ctx, StartOpts{
			EnableClickHouse: false,
			Persist:          true,
			SQLiteDir:        stateDir,
		})
		require.Nil(t, l)
		require.Nil(t, h)
		require.NoDirExists(t, filepath.Join(stateDir, "clickhouse"))
	})

	t.Run("missing binary fails fast and returns nil", func(t *testing.T) {
		done := make(chan execution.SyncLifecycleListener, 1)
		go func() {
			l, h := setupClickHouseDualWrite(ctx, StartOpts{
				EnableClickHouse:     true,
				Persist:              false,
				ClickHouseBinaryPath: "/nonexistent/clickhouse-binary",
			})
			require.Nil(t, h)
			done <- l
		}()

		select {
		case l := <-done:
			require.Nil(t, l)
		case <-time.After(5 * time.Second):
			t.Fatal("setupClickHouseDualWrite blocked instead of failing fast when binary is missing")
		}
	})
}

func TestClickHouseLiveEndToEnd(t *testing.T) {
	binPath, err := exec.LookPath("clickhouse")
	if err != nil {
		t.Skip("clickhouse binary not found on PATH; skipping live managed ClickHouse tests")
	}

	t.Run("ephemeral dual-write, query, insights, sessions, and clean shutdown", func(t *testing.T) {
		ctx := t.Context()
		l, h := setupClickHouseDualWrite(ctx, StartOpts{
			EnableClickHouse:     true,
			Persist:              false,
			ClickHouseBinaryPath: binPath,
		})
		require.NotNil(t, l)
		require.NotNil(t, h)
		ephemeralDir := h.DataDir
		require.NotEmpty(t, ephemeralDir)
		require.DirExists(t, ephemeralDir)

		stopped := false
		t.Cleanup(func() {
			if !stopped {
				stopDualWrite(context.Background(), l)
			}
		})

		queuedAt := time.Now().UTC().Truncate(time.Millisecond)
		startedAt := queuedAt.Add(10 * time.Millisecond)
		endedAt := queuedAt.Add(25 * time.Millisecond)

		rawEvt := event.Event{
			ID:        "evt-ch-e2e-1",
			Name:      "orders/created",
			Data:      map[string]any{"order_id": "ord-999"},
			Timestamp: queuedAt.UnixMilli(),
			Meta: event.EventMeta{
				Sessions: map[string]string{"user": "usr-42"},
			},
		}
		trackedEvt := event.NewBaseTrackedEvent(rawEvt, nil)
		evtBytes, err := json.Marshal(rawEvt)
		require.NoError(t, err)
		triggerEvts := []json.RawMessage{evtBytes}

		appID := uuid.New()
		fnID := uuid.New()
		cfg := sv2.InitConfig(&sv2.Config{
			StartedAt: startedAt,
			EventIDs:  []ulid.ULID{trackedEvt.GetInternalID()},
		})
		cfg.SetAppName("shop-app")
		cfg.SetFunctionSlug("shop-app-process-order")

		md := sv2.Metadata{
			ID: sv2.ID{
				RunID:      ulid.MustNew(ulid.Timestamp(queuedAt), rand.Reader),
				FunctionID: fnID,
				Tenant: sv2.Tenant{
					AccountID: consts.DevServerAccountID,
					EnvID:     consts.DevServerEnvID,
					AppID:     appID,
				},
			},
			Config: *cfg,
		}

		// Emit event + run lifecycle through the ClickHouse dual-write listener.
		l.OnEventReceived(ctx, trackedEvt)
		l.OnFunctionScheduled(ctx, md, queue.Item{}, triggerEvts)
		l.OnFunctionStarted(ctx, md, queue.Item{}, triggerEvts)
		l.OnFunctionFinished(ctx, md, queue.Item{}, triggerEvts, statev1.DriverResponse{
			Output: map[string]any{"processed": true},
		}, endedAt)

		// 1. Read back through chquery.Wrap.
		qm := chquery.Wrap(nil, h.Read, consts.DevServerAccountID, consts.DevServerEnvID)
		require.Eventually(t, func() bool {
			r, err := qm.GetTraceRun(ctx, cqrs.TraceRunIdentifier{RunID: md.ID.RunID})
			return err == nil && r.Status == enums.RunStatusCompleted
		}, 10*time.Second, 50*time.Millisecond, "run should land in ClickHouse runs table")

		require.Eventually(t, func() bool {
			evts, err := qm.GetEventsByInternalIDs(ctx, []ulid.ULID{trackedEvt.GetInternalID()})
			return err == nil && len(evts) == 1
		}, 10*time.Second, 50*time.Millisecond, "event should land in ClickHouse events table")

		// 2. Run Insights directly via h.ReadOnly.
		tr, err := chinsights.Transpile("SELECT id, status FROM runs", consts.DevServerAccountID, consts.DevServerEnvID)
		require.NoError(t, err)
		directRes, err := chinsights.Execute(ctx, h.ReadOnly, h.CancelQuery, tr)
		require.NoError(t, err)
		require.Len(t, directRes.Rows, 1)
		require.Equal(t, md.ID.RunID.String(), directRes.Rows[0][0])

		// 3. Run Insights via CoreAPI GraphQL resolver.
		gqlResolver := &resolvers.Resolver{
			ClickHouse: h,
			Data: &fakeClickHouseFunctionsCQRS{fns: []*cqrs.Function{
				{ID: fnID, Slug: "shop-app-process-order", Name: "Process Order"},
			}},
		}
		qr := gqlResolver.Query()

		showTablesRes, err := qr.Insights(ctx, "SHOW TABLES")
		require.NoError(t, err)
		require.Len(t, showTablesRes.Rows, 6)

		gqlInsightsRes, err := qr.Insights(ctx, "SELECT id, status FROM runs")
		require.NoError(t, err)
		require.Len(t, gqlInsightsRes.Columns, 2)
		require.Equal(t, "id", gqlInsightsRes.Columns[0].Name)
		require.Len(t, gqlInsightsRes.Rows, 1)
		require.Equal(t, md.ID.RunID.String(), gqlInsightsRes.Rows[0][0])
		require.NotNil(t, gqlInsightsRes.Info.PrimaryTable)
		require.Equal(t, "runs", *gqlInsightsRes.Info.PrimaryTable)

		gqlBadRes, err := qr.Insights(ctx, "SELECT * FROM nonexistent_table")
		require.NoError(t, err)
		require.Empty(t, gqlBadRes.Rows)
		require.Len(t, gqlBadRes.Diagnostics, 1)
		require.Equal(t, models.InsightsDiagnosticSeverityError, gqlBadRes.Diagnostics[0].Severity)

		// 4. Run Insights via API v2 REST service.
		v2Svc := apiv2.NewService(apiv2.ServiceOptions{ClickHouse: h})

		tablesResp, err := v2Svc.ListInsightsTables(ctx, &apiv2pb.ListInsightsTablesRequest{})
		require.NoError(t, err)
		require.Len(t, tablesResp.Data, 6)

		v2InsightsResp, err := v2Svc.QueryInsights(ctx, &apiv2pb.QueryInsightsRequest{
			Query: "SELECT id, status FROM runs",
		})
		require.NoError(t, err)
		require.Len(t, v2InsightsResp.Data.Rows, 1)
		require.Equal(t, md.ID.RunID.String(), v2InsightsResp.Data.Rows[0].Values[0].GetStringValue())
		require.Equal(t, "runs", v2InsightsResp.Data.Info.GetPrimaryTable())

		// 5. Run Sessions directly via h.Read, GQL resolver, and API v2 REST service.
		chKeys, err := chdashboards.ListSessionKeys(ctx, h.Read, consts.DevServerAccountID, consts.DevServerEnvID, chdashboards.SessionKeysOpts{Limit: 10})
		require.NoError(t, err)
		require.Len(t, chKeys.Keys, 1)
		require.Equal(t, "user", chKeys.Keys[0].Key)

		gqlKeys, err := qr.SessionKeys(ctx, nil, 10, nil)
		require.NoError(t, err)
		require.Len(t, gqlKeys.Nodes, 1)
		require.Equal(t, "user", gqlKeys.Nodes[0].SessionKey)

		gqlGroups, err := qr.Sessions(ctx, "user", nil, nil, 10, nil)
		require.NoError(t, err)
		require.Len(t, gqlGroups.Nodes, 1)
		require.Equal(t, "usr-42", gqlGroups.Nodes[0].SessionID)
		require.Equal(t, 1, gqlGroups.Nodes[0].RunCount)
		require.Len(t, gqlGroups.Nodes[0].Functions, 1)
		require.Equal(t, "Process Order", gqlGroups.Nodes[0].Functions[0].Name)

		gqlRuns, err := qr.SessionRuns(ctx, "user", "usr-42", nil, 10, nil)
		require.NoError(t, err)
		require.Len(t, gqlRuns.Nodes, 1)
		require.Equal(t, md.ID.RunID.String(), gqlRuns.Nodes[0].ID)

		totalCount, err := gqlResolver.SessionRunsConnection().TotalCount(ctx, gqlRuns)
		require.NoError(t, err)
		require.Equal(t, 1, totalCount)

		v2Keys, err := v2Svc.ListSessionKeys(ctx, &apiv2pb.ListSessionKeysRequest{})
		require.NoError(t, err)
		require.Len(t, v2Keys.Data, 1)
		require.Equal(t, "user", v2Keys.Data[0].Id)

		v2Sessions, err := v2Svc.ListSessions(ctx, &apiv2pb.ListSessionsRequest{SessionKey: "user"})
		require.NoError(t, err)
		require.Len(t, v2Sessions.Data, 1)
		require.Equal(t, "usr-42", v2Sessions.Data[0].Id)

		v2Runs, err := v2Svc.ListSessionRuns(ctx, &apiv2pb.ListSessionRunsRequest{SessionKey: "user", SessionId: "usr-42"})
		require.NoError(t, err)
		require.Len(t, v2Runs.Data, 1)
		require.Equal(t, md.ID.RunID.String(), v2Runs.Data[0].Id)

		badCursor := "not-a-valid-cursor!"
		_, err = v2Svc.ListSessionKeys(ctx, &apiv2pb.ListSessionKeysRequest{Cursor: &badCursor})
		require.Equal(t, codes.InvalidArgument, status.Code(err))

		// 6. Clean shutdown removes ephemeral ClickHouse temp dir.
		stopDualWrite(context.Background(), l)
		stopped = true
		require.NoDirExists(t, ephemeralDir, "ephemeral ClickHouse temp dir must be removed on close")
	})

	t.Run("persisted mode survives restart", func(t *testing.T) {
		ctx := t.Context()
		stateDir := t.TempDir()

		l1, h1 := setupClickHouseDualWrite(ctx, StartOpts{
			EnableClickHouse:     true,
			Persist:              true,
			SQLiteDir:            stateDir,
			ClickHouseBinaryPath: binPath,
		})
		require.NotNil(t, l1)
		require.NotNil(t, h1)
		require.Equal(t, filepath.Join(stateDir, "clickhouse"), h1.DataDir)

		evt := event.NewBaseTrackedEvent(event.Event{
			ID:   "evt-ch-persist-1",
			Name: "persist/check",
			Data: map[string]any{"k": "v"},
		}, nil)
		l1.OnEventReceived(ctx, evt)

		qm1 := chquery.Wrap(nil, h1.Read, consts.DevServerAccountID, consts.DevServerEnvID)
		require.Eventually(t, func() bool {
			evts, err := qm1.GetEventsByInternalIDs(ctx, []ulid.ULID{evt.GetInternalID()})
			return err == nil && len(evts) == 1
		}, 10*time.Second, 50*time.Millisecond)

		stopDualWrite(context.Background(), l1)
		require.DirExists(t, filepath.Join(stateDir, "clickhouse"))

		l2, h2 := setupClickHouseDualWrite(ctx, StartOpts{
			EnableClickHouse:     true,
			Persist:              true,
			SQLiteDir:            stateDir,
			ClickHouseBinaryPath: binPath,
		})
		require.NotNil(t, l2)
		require.NotNil(t, h2)
		t.Cleanup(func() { stopDualWrite(context.Background(), l2) })

		qm2 := chquery.Wrap(nil, h2.Read, consts.DevServerAccountID, consts.DevServerEnvID)
		evts, err := qm2.GetEventsByInternalIDs(ctx, []ulid.ULID{evt.GetInternalID()})
		require.NoError(t, err)
		require.Len(t, evts, 1)
		require.Equal(t, "persist/check", evts[0].EventName)
	})

	t.Run("remote mode connects to existing server and leaves it alive on close", func(t *testing.T) {
		ctx := t.Context()

		// Boot a local subprocess to act as the external ClickHouse server.
		extL, extH := setupClickHouseDualWrite(ctx, StartOpts{
			EnableClickHouse:     true,
			ClickHouseBinaryPath: binPath,
		})
		require.NotNil(t, extL)
		require.NotNil(t, extH)
		t.Cleanup(func() { stopDualWrite(context.Background(), extL) })

		// Read the bootstrap admin password from users.xml to create dedicated
		// remote users on the external server and exercise ModeRemote end-to-end.
		usersBytes, err := os.ReadFile(filepath.Join(extH.ConfigDir, "users.xml"))
		require.NoError(t, err)
		var parsedUsers struct {
			Users struct {
				Default struct {
					Password string `xml:"password"`
				} `xml:"default"`
			} `xml:"users"`
		}
		require.NoError(t, xml.Unmarshal(usersBytes, &parsedUsers))

		adminConn, err := clickhouse.Open(&clickhouse.Options{
			Addr: []string{extH.TCPAddr},
			Auth: clickhouse.Auth{
				Database: extH.Database,
				Username: "default",
				Password: parsedUsers.Users.Default.Password,
			},
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = adminConn.Close() })

		require.NoError(t, adminConn.Exec(ctx, "CREATE USER IF NOT EXISTS ext_rw IDENTIFIED WITH plaintext_password BY 'ext_rw_pw'"))
		require.NoError(t, adminConn.Exec(ctx, fmt.Sprintf("GRANT SELECT, INSERT ON %s.* TO ext_rw", extH.Database)))
		require.NoError(t, adminConn.Exec(ctx, "CREATE USER IF NOT EXISTS ext_ins IDENTIFIED WITH plaintext_password BY 'ext_ins_pw' SETTINGS readonly = 2"))
		require.NoError(t, adminConn.Exec(ctx, fmt.Sprintf("GRANT SELECT ON %s.insights_events TO ext_ins", extH.Database)))

		remL, remH := setupClickHouseDualWrite(ctx, StartOpts{
			EnableClickHouse:         true,
			ClickHouseMode:           "remote",
			ClickHouseDSN:            fmt.Sprintf("clickhouse://ext_rw:ext_rw_pw@%s/%s", extH.TCPAddr, extH.Database),
			ClickHouseReadOnlyDSN:    fmt.Sprintf("clickhouse://ext_ins:ext_ins_pw@%s/%s", extH.TCPAddr, extH.Database),
			ClickHouseSkipMigrations: true,
		})
		require.NotNil(t, remL)
		require.NotNil(t, remH)
		require.Equal(t, chdriver.ModeRemote, remH.Mode)
		require.False(t, remH.Caps.IsLocal)
		require.NotNil(t, remH.ReadOnly)

		evt := event.NewBaseTrackedEvent(event.Event{
			ID:   "evt-ch-remote-1",
			Name: "remote/check",
			Data: map[string]any{"ok": true},
		}, nil)
		remL.OnEventReceived(ctx, evt)

		qm := chquery.Wrap(nil, remH.Read, consts.DevServerAccountID, consts.DevServerEnvID)
		require.Eventually(t, func() bool {
			evts, err := qm.GetEventsByInternalIDs(ctx, []ulid.ULID{evt.GetInternalID()})
			return err == nil && len(evts) == 1
		}, 10*time.Second, 50*time.Millisecond)

		tr, err := chinsights.Transpile("SELECT name FROM events WHERE name = 'remote/check'", consts.DevServerAccountID, consts.DevServerEnvID)
		require.NoError(t, err)
		res, err := chinsights.Execute(ctx, remH.ReadOnly, remH.CancelQuery, tr)
		require.NoError(t, err)
		require.Len(t, res.Rows, 1)

		// Closing the remote handle must NOT stop the external ClickHouse server.
		stopDualWrite(context.Background(), remL)
		require.NoError(t, extH.Read.Ping(ctx))

		// Remote mode without --clickhouse-readonly-dsn keeps dual-write and reads
		// working while leaving ReadOnly nil (never falling back to RW creds).
		remNoROL, remNoROH := setupClickHouseDualWrite(ctx, StartOpts{
			EnableClickHouse:         true,
			ClickHouseMode:           "remote",
			ClickHouseDSN:            fmt.Sprintf("clickhouse://ext_rw:ext_rw_pw@%s/%s", extH.TCPAddr, extH.Database),
			ClickHouseSkipMigrations: true,
		})
		require.NotNil(t, remNoROL)
		require.NotNil(t, remNoROH)
		require.Nil(t, remNoROH.ReadOnly)
		require.True(t, remNoROH.Alive())

		evt2 := event.NewBaseTrackedEvent(event.Event{
			ID:   "evt-ch-remote-no-ro",
			Name: "remote/no-ro-check",
			Data: map[string]any{"ok": true},
		}, nil)
		remNoROL.OnEventReceived(ctx, evt2)

		qmNoRO := chquery.Wrap(nil, remNoROH.Read, consts.DevServerAccountID, consts.DevServerEnvID)
		require.Eventually(t, func() bool {
			evts, err := qmNoRO.GetEventsByInternalIDs(ctx, []ulid.ULID{evt2.GetInternalID()})
			return err == nil && len(evts) == 1
		}, 10*time.Second, 50*time.Millisecond)

		stopDualWrite(context.Background(), remNoROL)
		require.NoError(t, extH.Read.Ping(ctx))
	})
}

func TestSafeDebugProfilerBlocksCmdlineAndVars(t *testing.T) {
	h := safeDebugProfiler()

	for _, blocked := range []string{
		"/debug/pprof/cmdline",
		"/debug//pprof/cmdline",
		"/pprof/cmdline",
		"/pprof/cmdline/",
		"/debug/vars",
		"/vars",
		"/vars/",
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, blocked, nil)
		h.ServeHTTP(rec, req)
		require.Equal(t, http.StatusNotFound, rec.Code, "expected %s to be blocked (404)", blocked)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/pprof/", nil)
	h.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
}
