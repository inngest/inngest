package resolvers

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"
	chdashboards "github.com/inngest/inngest/pkg/clickhouse/dashboards"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/coreapi/graph/models"
)

// maxScoreFunctionIDs caps the function multi-select, mirroring Cloud's
// api/gql/resolver/scores.go.
const maxScoreFunctionIDs = 50

// ScoreNames backs Query.scoreNames, reading score metadata from qr.ClickHouse
// via pkg/clickhouse/dashboards (the OSS counterpart of Cloud's
// api/gql/resolver/scores.go).
func (qr *queryResolver) ScoreNames(
	ctx context.Context,
	functionIDs []uuid.UUID,
	filter models.ScoreFilter,
) ([]*models.Score, error) {
	if qr.ClickHouse == nil {
		return nil, fmt.Errorf("scores requires dual-write (--clickhouse) to be enabled")
	}
	if len(functionIDs) > maxScoreFunctionIDs {
		return nil, fmt.Errorf("too many functionIDs: got %d, max %d", len(functionIDs), maxScoreFunctionIDs)
	}

	from, until := scoreTimeRange(filter.TimeRange)
	names, err := chdashboards.ListScoreNames(ctx, qr.ClickHouse.Read, consts.DevServerAccountID, consts.DevServerEnvID, chdashboards.ScoreNamesOpts{
		FunctionIDs: functionIDs,
		From:        from,
		Until:       until,
	})
	if err != nil {
		return nil, err
	}

	out := make([]*models.Score, len(names))
	for i, n := range names {
		out[i] = toGQLCHScore(n)
	}
	return out, nil
}

// ScoreTimeSeries backs Query.scoreTimeSeries, returning dense epoch-aligned
// score buckets from qr.ClickHouse via pkg/clickhouse/dashboards.
func (qr *queryResolver) ScoreTimeSeries(
	ctx context.Context,
	functionIDs []uuid.UUID,
	filter models.ScoreFilter,
	scoreNames []string,
	bucketSeconds *int,
) ([]*models.ScoreSeries, error) {
	if qr.ClickHouse == nil {
		return nil, fmt.Errorf("scores requires dual-write (--clickhouse) to be enabled")
	}
	if len(functionIDs) > maxScoreFunctionIDs {
		return nil, fmt.Errorf("too many functionIDs: got %d, max %d", len(functionIDs), maxScoreFunctionIDs)
	}

	var bucket uint32
	if bucketSeconds != nil && *bucketSeconds > 0 {
		bucket = uint32(min(*bucketSeconds, math.MaxUint32))
	}

	from, until := scoreTimeRange(filter.TimeRange)
	series, err := chdashboards.GetScoreTimeSeries(ctx, qr.ClickHouse.Read, consts.DevServerAccountID, consts.DevServerEnvID, chdashboards.ScoreTimeSeriesOpts{
		FunctionIDs:   functionIDs,
		From:          from,
		Until:         until,
		ScoreNames:    scoreNames,
		BucketSeconds: bucket,
	})
	if err != nil {
		return nil, err
	}

	out := make([]*models.ScoreSeries, len(series))
	for i, s := range series {
		out[i] = toGQLCHScoreSeries(s)
	}
	return out, nil
}

func scoreTimeRange(input *models.TimeRangeInput) (from, until time.Time) {
	if input == nil {
		return time.Time{}, time.Time{}
	}
	if input.Until != nil {
		until = input.Until.UTC()
	}
	return input.From.UTC(), until
}

func toGQLCHScore(s chdashboards.Score) *models.Score {
	return &models.Score{
		Name: s.Name,
		Kind: toGQLCHScoreKind(s.Kind),
	}
}

func toGQLCHScoreKind(k chdashboards.ScoreKind) models.ScoreKind {
	if k == chdashboards.ScoreKindBoolean {
		return models.ScoreKindBoolean
	}
	return models.ScoreKindNumeric
}

func toGQLCHScoreSeries(s chdashboards.ScoreSeries) *models.ScoreSeries {
	buckets := make([]*models.ScoreBucket, len(s.Buckets))
	for i, b := range s.Buckets {
		buckets[i] = &models.ScoreBucket{
			BucketStart: b.BucketStart,
			RunCount:    int(b.RunCount),
			Avg:         b.Avg,
			Max:         b.Max,
			P50:         b.P50,
			P90:         b.P90,
			P99:         b.P99,
			TrueCount:   nullableUint64ToInt(b.TrueCount),
			FalseCount:  nullableUint64ToInt(b.FalseCount),
		}
	}
	return &models.ScoreSeries{
		ScoreName:     s.ScoreName,
		Kind:          toGQLCHScoreKind(s.Kind),
		BucketSeconds: int(s.BucketSeconds),
		Buckets:       buckets,
	}
}

func nullableUint64ToInt(v *uint64) *int {
	if v == nil {
		return nil
	}
	out := int(*v)
	return &out
}
