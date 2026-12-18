package resolvers

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	chdriver "github.com/inngest/inngest/pkg/clickhouse/driver"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/coreapi/graph/models"
	chdb "github.com/inngest/inngest/pkg/db/clickhouse"
	"github.com/stretchr/testify/require"
)

func newTestClickHouseForResolvers(t *testing.T) *chdriver.Handle {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	h, err := chdriver.Open(ctx, chdriver.Options{
		Mode:     chdriver.ModeSubprocess,
		Database: "resolvers_scores_test",
		Persist:  false,
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer closeCancel()
		_ = h.Close(closeCtx)
	})
	require.NoError(t, chdb.Migrate(ctx, h, chdb.MigrateOptions{}))
	return h
}

func insertGQLScoreMetadata(t *testing.T, conn driver.Conn, appID, functionID uuid.UUID, runID, spanID, scope, kind string, values any, queuedAt time.Time) {
	t.Helper()
	raw, err := json.Marshal(values)
	require.NoError(t, err)
	batch, err := conn.PrepareBatch(t.Context(), `
INSERT INTO run_metadata
  (account_id, env_id, run_id, run_queued_at, app_id, app_name, function_id, function_slug, span_id, scope, kind, is_user, values, created_at)`)
	require.NoError(t, err)
	defer batch.Close()
	require.NoError(t, batch.Append(
		consts.DevServerAccountID, consts.DevServerEnvID,
		runID, queuedAt.UTC(),
		appID, "app", functionID, "fn",
		spanID, scope, kind, false, string(raw), queuedAt.UTC().Add(time.Second),
	))
	require.NoError(t, batch.Send())
}

func TestScores_RequiresClickHouse(t *testing.T) {
	r := &Resolver{ClickHouse: nil}
	qr := r.Query().(*queryResolver)

	now := time.Now().UTC()
	filter := models.ScoreFilter{
		TimeRange: &models.TimeRangeInput{From: now.Add(-time.Hour), Until: &now},
	}

	_, err := qr.ScoreNames(t.Context(), nil, filter)
	require.Error(t, err)
	require.Contains(t, err.Error(), "requires dual-write")

	_, err = qr.ScoreTimeSeries(t.Context(), nil, filter, nil, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "requires dual-write")
}

func TestScoresEndToEnd(t *testing.T) {
	h := newTestClickHouseForResolvers(t)
	appID, fnA, fnB := uuid.New(), uuid.New(), uuid.New()
	r := &Resolver{ClickHouse: h}
	qr := r.Query().(*queryResolver)

	from := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	until := from.Add(20 * time.Minute)
	filter := models.ScoreFilter{
		TimeRange: &models.TimeRangeInput{From: from, Until: &until},
	}

	insertGQLScoreMetadata(t, h.Write, appID, fnA, "r1", "s1", "step", "score.quality", map[string]any{"value": 0.8}, from.Add(2*time.Minute))
	insertGQLScoreMetadata(t, h.Write, appID, fnA, "r2", "s2", "run", "score.quality", map[string]any{"value": 1.0}, from.Add(4*time.Minute))
	insertGQLScoreMetadata(t, h.Write, appID, fnA, "r1", "s1", "step", "score.passed", map[string]any{"value": true}, from.Add(2*time.Minute))
	insertGQLScoreMetadata(t, h.Write, appID, fnB, "r3", "s3", "step", "score.fn_b_metric", map[string]any{"value": 5.0}, from.Add(12*time.Minute))

	t.Run("ScoreNames", func(t *testing.T) {
		got, err := qr.ScoreNames(t.Context(), nil, filter)
		require.NoError(t, err)
		require.Equal(t, []*models.Score{
			{Name: "fn_b_metric", Kind: models.ScoreKindNumeric},
			{Name: "passed", Kind: models.ScoreKindBoolean},
			{Name: "quality", Kind: models.ScoreKindNumeric},
		}, got)

		gotFnA, err := qr.ScoreNames(t.Context(), []uuid.UUID{fnA}, filter)
		require.NoError(t, err)
		require.Equal(t, []*models.Score{
			{Name: "passed", Kind: models.ScoreKindBoolean},
			{Name: "quality", Kind: models.ScoreKindNumeric},
		}, gotFnA)
	})

	t.Run("ScoreTimeSeries", func(t *testing.T) {
		bucketSec := 600
		got, err := qr.ScoreTimeSeries(t.Context(), []uuid.UUID{fnA}, filter, []string{"quality", "passed"}, &bucketSec)
		require.NoError(t, err)
		require.Len(t, got, 2)

		// Preserves discovered order: passed, quality.
		require.Equal(t, "passed", got[0].ScoreName)
		require.Equal(t, models.ScoreKindBoolean, got[0].Kind)
		require.Equal(t, 600, got[0].BucketSeconds)
		require.Len(t, got[0].Buckets, 2)
		require.Equal(t, 1, got[0].Buckets[0].RunCount)
		require.NotNil(t, got[0].Buckets[0].TrueCount)
		require.Equal(t, 1, *got[0].Buckets[0].TrueCount)
		require.NotNil(t, got[0].Buckets[0].FalseCount)
		require.Equal(t, 0, *got[0].Buckets[0].FalseCount)
		require.Equal(t, 0, got[0].Buckets[1].RunCount)
		require.Nil(t, got[0].Buckets[1].TrueCount)

		require.Equal(t, "quality", got[1].ScoreName)
		require.Equal(t, models.ScoreKindNumeric, got[1].Kind)
		require.Len(t, got[1].Buckets, 2)
		require.Equal(t, 2, got[1].Buckets[0].RunCount)
		require.NotNil(t, got[1].Buckets[0].Avg)
		require.InDelta(t, 0.9, *got[1].Buckets[0].Avg, 1e-9)
		require.Nil(t, got[1].Buckets[0].TrueCount)
		require.Nil(t, got[1].Buckets[0].FalseCount)
	})

	t.Run("TooManyFunctionIDs", func(t *testing.T) {
		ids := make([]uuid.UUID, maxScoreFunctionIDs+1)
		for i := range ids {
			ids[i] = uuid.New()
		}
		_, err := qr.ScoreNames(t.Context(), ids, filter)
		require.Error(t, err)
		require.Contains(t, err.Error(), "too many functionIDs")

		_, err = qr.ScoreTimeSeries(t.Context(), ids, filter, nil, nil)
		require.Error(t, err)
		require.Contains(t, err.Error(), "too many functionIDs")
	})
}
