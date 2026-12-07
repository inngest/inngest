package queue

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution/state"
	"github.com/inngest/inngest/pkg/util/errs"
	"github.com/jonboulle/clockwork"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

type panicAcquireManager struct {
	constraintapi.CapacityManager
	acquireCalled bool
}

func (m *panicAcquireManager) Acquire(_ context.Context, _ *constraintapi.CapacityAcquireRequest) (*constraintapi.CapacityAcquireResponse, errs.InternalError) {
	m.acquireCalled = true
	return nil, errs.Wrap(0, false, "Acquire must not be called for KindFinalize")
}

func TestKindFinalizeDecodePayload(t *testing.T) {
	raw, err := json.Marshal(Item{
		Kind:        KindFinalize,
		WorkspaceID: uuid.New(),
		Identifier: state.Identifier{
			AccountID:   uuid.New(),
			WorkspaceID: uuid.New(),
			AppID:       uuid.New(),
			WorkflowID:  uuid.New(),
			RunID:       ulid.Make(),
		},
	})
	require.NoError(t, err)

	var decoded Item
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Equal(t, KindFinalize, decoded.Kind)
	require.Nil(t, decoded.Payload)
	require.False(t, decoded.IsStepKind())
	require.Equal(t, int64(0), decoded.GetPriorityFactor())

	qi := QueueItem{
		AtMS: time.Now().Add(time.Hour).UnixMilli(),
		Data: decoded,
	}
	require.False(t, qi.IsPromotableScore())
	require.False(t, qi.RequiresPromotionJob(time.Now()))
}

func TestKindFinalizeSkipsConstraintChecks(t *testing.T) {
	ctx := context.Background()
	shard := &requeueErrorShard{
		mockShardForIterator: &mockShardForIterator{name: "test"},
	}
	registry, err := NewSingleShardRegistry(shard)
	require.NoError(t, err)

	mgr := &panicAcquireManager{}
	q, err := New(ctx, "test", registry, WithCapacityManager(mgr))
	require.NoError(t, err)

	accountID := uuid.New()
	envID := uuid.New()
	fnID := uuid.New()
	item := &QueueItem{
		ID:          "finalize-item",
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data: Item{
			Kind:        KindFinalize,
			WorkspaceID: envID,
			Identifier: state.Identifier{
				AccountID:   accountID,
				WorkspaceID: envID,
				AppID:       uuid.New(),
				WorkflowID:  fnID,
				RunID:       ulid.Make(),
			},
			Semaphores: []constraintapi.Semaphore{
				{
					ID:      constraintapi.SemaphoreIDFn(fnID),
					Weight:  1,
					Release: constraintapi.SemaphoreReleaseManual,
				},
			},
		},
	}
	sp := ItemShadowPartition(ctx, *item)
	bl := ItemBacklog(ctx, *item)
	constraints := PartitionConstraintConfig{
		Concurrency: PartitionConcurrency{
			AccountConcurrency:  1,
			FunctionConcurrency: 1,
		},
	}

	res, err := q.ItemLeaseConstraintCheck(ctx, &sp, &bl, constraints, item, time.Now())
	require.NoError(t, err)
	require.Equal(t, enums.QueueConstraintNotLimited, res.LimitingConstraint)
	require.Nil(t, res.CapacityLease)
	require.False(t, mgr.acquireCalled)
}

func TestProcessItemKindFinalizeNeverDropsAndCapsBackoff(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 7, 1, 0, 0, 0, time.UTC)
	clk := clockwork.NewFakeClockAt(now)

	maxOne := 1
	tests := []struct {
		name        string
		attempt     int
		runErr      error
		wantDelay   time.Duration
		wantAttempt int
	}{
		{
			name:        "plain error past MaxAttempts still requeues",
			attempt:     0,
			runErr:      errors.New("semaphore release failed"),
			wantDelay:   1 * time.Second,
			wantAttempt: 1,
		},
		{
			name:        "NeverRetryError still requeues KindFinalize",
			attempt:     2,
			runErr:      NeverRetryError(errors.New("must not drop finalize")),
			wantDelay:   5 * time.Second,
			wantAttempt: 3,
		},
		{
			name:        "high attempt caps backoff at 60s",
			attempt:     99,
			runErr:      errors.New("persistent error"),
			wantDelay:   60 * time.Second,
			wantAttempt: 100,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			shard := &requeueErrorShard{
				mockShardForIterator: &mockShardForIterator{name: "test"},
			}
			registry, err := NewSingleShardRegistry(shard)
			require.NoError(t, err)

			q, err := New(ctx, "test", registry, WithClock(clk))
			require.NoError(t, err)

			leaseID := ulid.Make()
			qi := QueueItem{
				ID:         "finalize-item",
				AtMS:       now.UnixMilli(),
				WallTimeMS: now.UnixMilli(),
				FunctionID: uuid.New(),
				LeaseID:    &leaseID,
				Data: Item{
					Kind:        KindFinalize,
					Attempt:     tc.attempt,
					MaxAttempts: &maxOne,
					Identifier: state.Identifier{
						AccountID:   uuid.New(),
						WorkspaceID: uuid.New(),
						AppID:       uuid.New(),
						WorkflowID:  uuid.New(),
						RunID:       ulid.Make(),
					},
				},
			}

			_, err = q.ProcessItem(ctx, ProcessItem{I: qi}, func(_ context.Context, _ RunInfo, _ Item) (RunResult, error) {
				return RunResult{}, tc.runErr
			})
			require.NoError(t, err)
			require.Len(t, shard.requeued, 1, "KindFinalize must always be requeued on error")
			require.Equal(t, tc.wantAttempt, shard.requeued[0].Data.Attempt)
			require.Equal(t, now.Add(tc.wantDelay).UnixMilli(), shard.requeued[0].AtMS)
		})
	}
}
