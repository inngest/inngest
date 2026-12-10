package devserver

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"os/exec"
	"testing"
	"time"

	"github.com/google/uuid"
	apiv2 "github.com/inngest/inngest/pkg/api/v2"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/coreapi/graph/models"
	"github.com/inngest/inngest/pkg/coreapi/graph/resolvers"
	"github.com/inngest/inngest/pkg/cqrs"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/execution"
	"github.com/inngest/inngest/pkg/execution/queue"
	statev1 "github.com/inngest/inngest/pkg/execution/state"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/tracing"
	apiv2pb "github.com/inngest/inngest/proto/gen/api/v2"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
)

type stubScoreRunService struct {
	sv2.RunService
	md sv2.Metadata
}

func (s *stubScoreRunService) LoadMetadata(_ context.Context, _ sv2.ID, _ ...sv2.LoadMetadataOption) (sv2.Metadata, error) {
	return s.md, nil
}

func TestClickHouseScoreProviderRoundTrip(t *testing.T) {
	binPath, err := exec.LookPath("clickhouse")
	if err != nil {
		t.Skip("local clickhouse binary not found in PATH")
	}

	ctx := t.Context()
	l, h := setupClickHouseDualWrite(ctx, StartOpts{
		EnableClickHouse:     true,
		ClickHouseBinaryPath: binPath,
	})
	require.NotNil(t, l)
	require.NotNil(t, h)
	t.Cleanup(func() { stopDualWrite(context.Background(), l) })

	now := time.Now().UTC().Truncate(time.Millisecond)
	runID := ulid.MustNew(ulid.Timestamp(now), rand.Reader)
	fnID := uuid.New()
	appID := uuid.New()

	rawEvt := event.Event{
		ID:        "evt-ch-score-1",
		Name:      "score/test",
		Data:      map[string]any{"x": 1},
		Timestamp: now.UnixMilli(),
	}
	trackedEvt := event.NewBaseTrackedEvent(rawEvt, nil)
	evtBytes, err := json.Marshal(rawEvt)
	require.NoError(t, err)
	triggerEvts := []json.RawMessage{evtBytes}

	cfg := sv2.InitConfig(&sv2.Config{
		StartedAt: now.Add(5 * time.Millisecond),
		EventIDs:  []ulid.ULID{trackedEvt.GetInternalID()},
	})
	cfg.SetAppName("score-app")
	cfg.SetFunctionSlug("score-app-fn")

	md := sv2.Metadata{
		ID: sv2.ID{
			RunID:      runID,
			FunctionID: fnID,
			Tenant: sv2.Tenant{
				AccountID: consts.DevServerAccountID,
				EnvID:     consts.DevServerEnvID,
				AppID:     appID,
			},
		},
		Config: *cfg,
	}

	l.OnFunctionScheduled(ctx, md, queue.Item{}, triggerEvts)
	l.OnFunctionStarted(ctx, md, queue.Item{}, triggerEvts)
	l.OnFunctionFinished(ctx, md, queue.Item{}, triggerEvts, statev1.DriverResponse{
		StatusCode: 200,
		Output:     map[string]any{"ok": true},
	}, now.Add(20*time.Millisecond))

	scoreProvider := apiv2.NewStateScoreProvider(apiv2.StateScoreProviderOptions{
		State:                  &stubScoreRunService{md: md},
		TracerProvider:         tracing.NewNoopTracerProvider(),
		SyncLifecycleListeners: []execution.SyncLifecycleListener{l},
		Auth: func(context.Context) (uuid.UUID, uuid.UUID, error) {
			return consts.DevServerAccountID, consts.DevServerEnvID, nil
		},
	})
	v2Svc := apiv2.NewService(apiv2.ServiceOptions{
		ClickHouse: h,
		Scores:     scoreProvider,
	})

	_, err = v2Svc.CreateScore(ctx, &apiv2pb.CreateScoreRequest{
		RunId: runID.String(),
		Scores: []*apiv2pb.CreateScoreInput{
			{
				Name:  "accuracy",
				Value: structpb.NewNumberValue(0.95),
				Experiment: &apiv2pb.ScoreExperiment{
					Id:      "routing/v1",
					Variant: "treatment",
				},
			},
			{
				Name:  "passed",
				Value: structpb.NewBoolValue(true),
			},
		},
	})
	require.NoError(t, err)

	gqlResolver := &resolvers.Resolver{
		Data:       &fakeClickHouseFunctionsCQRS{fns: []*cqrs.Function{{ID: fnID, Slug: "score-app-fn"}}},
		ClickHouse: h,
	}
	qr := gqlResolver.Query()
	filter := models.ScoreFilter{
		TimeRange: &models.TimeRangeInput{From: now.Add(-5 * time.Minute)},
	}

	// Wait for both the metadata batcher (run_metadata -> ScoreNames) and the
	// span batcher (run_trace_spans -> runs, joined by ListExperiments) to flush.
	require.Eventually(t, func() bool {
		names, err := qr.ScoreNames(ctx, nil, filter)
		if err != nil || len(names) != 2 {
			return false
		}
		exps, err := v2Svc.ListExperiments(ctx, &apiv2pb.ListExperimentsRequest{})
		return err == nil && len(exps.Data) == 1
	}, 10*time.Second, 50*time.Millisecond)

	names, err := qr.ScoreNames(ctx, nil, filter)
	require.NoError(t, err)
	require.Len(t, names, 2)

	bucketSec := 60
	series, err := qr.ScoreTimeSeries(ctx, nil, filter, nil, &bucketSec)
	require.NoError(t, err)
	require.Len(t, series, 2)

	exps, err := v2Svc.ListExperiments(ctx, &apiv2pb.ListExperimentsRequest{})
	require.NoError(t, err)
	require.Len(t, exps.Data, 1)
	require.Equal(t, "routing/v1", exps.Data[0].Id)
}
