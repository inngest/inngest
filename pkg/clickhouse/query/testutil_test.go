package query

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/google/uuid"
	chdriver "github.com/inngest/inngest/pkg/clickhouse/driver"
	chtracing "github.com/inngest/inngest/pkg/clickhouse/tracing"
	"github.com/inngest/inngest/pkg/cqrs"
	chdb "github.com/inngest/inngest/pkg/db/clickhouse"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/tracing/meta"
	tracingv3 "github.com/inngest/inngest/pkg/tracing/v3"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

var (
	sharedCHHandle *chdriver.Handle
	sharedCHErr    error
	hasClickHouse  bool
)

func TestMain(m *testing.M) {
	if _, err := exec.LookPath("clickhouse"); err == nil {
		hasClickHouse = true
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		h, err := chdriver.Open(ctx, chdriver.Options{
			Mode:    chdriver.ModeAuto,
			Persist: false,
		})
		if err != nil {
			sharedCHErr = fmt.Errorf("opening managed clickhouse: %w", err)
		} else if err := chdb.Migrate(ctx, h, chdb.MigrateOptions{}); err != nil {
			_ = h.Close(context.Background())
			sharedCHErr = fmt.Errorf("migrating clickhouse: %w", err)
		} else {
			sharedCHHandle = h
		}
		cancel()
	}

	code := m.Run()

	if sharedCHHandle != nil {
		closeCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		_ = sharedCHHandle.Close(closeCtx)
		cancel()
	}
	os.Exit(code)
}

func requireClickHouse(t *testing.T) *chdriver.Handle {
	t.Helper()
	if !hasClickHouse {
		t.Skip("local clickhouse binary not found in PATH")
	}
	require.NoError(t, sharedCHErr, "shared ClickHouse setup failed")
	require.NotNil(t, sharedCHHandle)
	return sharedCHHandle
}

func newTestManager(t *testing.T, underlying cqrs.Manager, accountID, envID uuid.UUID) (*Manager, *chtracing.ClickHouseInserter) {
	t.Helper()
	h := requireClickHouse(t)
	m := Wrap(underlying, h.Read, accountID, envID).(*Manager)
	ins := chtracing.NewClickHouseInserter(h.Write)
	return m, ins
}

type fakeManager struct {
	cqrs.Manager
	apps      map[string]*cqrs.App
	appErr    error
	functions []*cqrs.Function
	fnErr     error
}

func (f *fakeManager) GetAppByName(_ context.Context, _ uuid.UUID, name string) (*cqrs.App, error) {
	if f.appErr != nil {
		return nil, f.appErr
	}
	if app, ok := f.apps[name]; ok {
		return app, nil
	}
	return nil, sql.ErrNoRows
}

func (f *fakeManager) GetFunctions(_ context.Context) ([]*cqrs.Function, error) {
	if f.fnErr != nil {
		return nil, f.fnErr
	}
	return f.functions, nil
}

type runSpanSeed struct {
	AccountID         uuid.UUID
	EnvID             uuid.UUID
	AppID             uuid.UUID
	FunctionID        uuid.UUID
	AppName           string
	FunctionSlug      string
	RunID             ulid.ULID
	TraceID           string
	SpanID            string
	ParentSpanID      string
	Name              string
	QueuedAt          time.Time
	StartedAt         *time.Time
	EndedAt           *time.Time
	Status            enums.StepStatus
	EventIDs          []string
	Inputs            json.RawMessage
	OutputEnvelope    *string
	DeferParentFnSlug string
	DeferParentRunIDs []string
	ExtraAttrs        map[string]any
}

func insertRunSpan(t *testing.T, ctx context.Context, ins *chtracing.ClickHouseInserter, s runSpanSeed) {
	t.Helper()
	if s.AppID == uuid.Nil {
		s.AppID = uuid.New()
	}
	if s.FunctionID == uuid.Nil {
		s.FunctionID = uuid.New()
	}
	if s.AppName == "" {
		s.AppName = "test-app"
	}
	if s.FunctionSlug == "" {
		s.FunctionSlug = "test-fn"
	}
	if s.TraceID == "" {
		s.TraceID = "trace-" + s.RunID.String()
	}
	if s.SpanID == "" {
		s.SpanID = "span-" + s.Name + "-" + s.RunID.String()
	}

	attrs := map[string]any{
		meta.Attrs.DynamicStatus.Key(): s.Status.String(),
		meta.Attrs.ScheduledAt.Key():   fmt.Sprintf("%d", s.QueuedAt.UnixMilli()),
	}
	if s.StartedAt != nil {
		attrs[meta.Attrs.StartedAt.Key()] = fmt.Sprintf("%d", s.StartedAt.UnixMilli())
	}
	if s.EndedAt != nil {
		attrs[meta.Attrs.EndedAt.Key()] = fmt.Sprintf("%d", s.EndedAt.UnixMilli())
	}
	if len(s.EventIDs) > 0 {
		attrs[meta.Attrs.EventIDs.Key()] = s.EventIDs
	}
	if s.DeferParentFnSlug != "" {
		attrs[meta.Attrs.DeferParentFnSlug.Key()] = s.DeferParentFnSlug
	}
	if len(s.DeferParentRunIDs) > 0 {
		attrs[meta.Attrs.DeferParentRunIDs.Key()] = s.DeferParentRunIDs
	}
	for k, v := range s.ExtraAttrs {
		attrs[k] = v
	}

	attrsRaw, err := json.Marshal(attrs)
	require.NoError(t, err)

	var outputRaw, errorRaw json.RawMessage
	if s.OutputEnvelope != nil {
		data, errVal, _ := cqrs.SplitSpanOutputEnvelope([]byte(*s.OutputEnvelope))
		if data != nil {
			outputRaw = json.RawMessage(data)
		}
		if errVal != nil {
			errorRaw = json.RawMessage(errVal)
		}
	}

	endTime := s.QueuedAt
	if s.EndedAt != nil {
		endTime = *s.EndedAt
	} else if s.StartedAt != nil {
		endTime = *s.StartedAt
	}

	err = ins.InsertSpans(ctx, []tracingv3.Span{{
		AccountID:    s.AccountID,
		EnvID:        s.EnvID,
		RunID:        s.RunID,
		RunQueuedAt:  s.QueuedAt,
		AppID:        s.AppID,
		AppName:      s.AppName,
		FunctionID:   s.FunctionID,
		FunctionSlug: s.FunctionSlug,
		TraceID:      s.TraceID,
		SpanID:       s.SpanID,
		ParentSpanID: s.ParentSpanID,
		Name:         s.Name,
		StartTime:    s.QueuedAt,
		EndTime:      endTime,
		Attributes:   attrsRaw,
		Input:        s.Inputs,
		Output:       outputRaw,
		Error:        errorRaw,
	}})
	require.NoError(t, err)
}
