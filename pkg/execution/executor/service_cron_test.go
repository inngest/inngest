package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/cqrs"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution"
	"github.com/inngest/inngest/pkg/execution/cron"
	"github.com/inngest/inngest/pkg/execution/queue"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// cronTickExecutor answers every schedule request with err.
type cronTickExecutor struct {
	execution.Executor
	err error
}

func (e cronTickExecutor) Schedule(context.Context, execution.ScheduleRequest) (*ulid.ULID, *sv2.Metadata, error) {
	return nil, nil, e.err
}

// cronTickManager records the ticks that the handler moves on from.
type cronTickManager struct {
	cron.CronManager
	from []cron.CronItem
}

func (m *cronTickManager) ScheduleNext(_ context.Context, ci cron.CronItem) (*cron.CronItem, error) {
	m.from = append(m.from, ci)
	return nil, nil
}

func TestHandleCronScheduleResult(t *testing.T) {
	const expr = "* * * * *"

	tests := []struct {
		name string
		err  error
		// retried is true when the queue must run the same tick again.
		retried bool
	}{
		{name: "scheduled"},
		{name: "already scheduled", err: queue.ErrQueueItemExists},
		{name: "rate limited", err: ErrFunctionRateLimited},
		{name: "debounced", err: ErrFunctionDebounced},
		{name: "singleton run in progress", err: SkippedError{Reason: enums.SkipReasonSingleton}},
		{name: "unexpected error", err: fmt.Errorf("redis is down"), retried: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fn := inngest.Function{
				ID:              uuid.New(),
				FunctionVersion: 1,
				Name:            "cron",
				Slug:            "cron",
				Triggers:        inngest.MultipleTriggers{{CronTrigger: &inngest.CronTrigger{Cron: expr}}},
			}
			conf, err := json.Marshal(fn)
			require.NoError(t, err)

			croner := &cronTickManager{}
			s := &Service{
				exec:      cronTickExecutor{err: tt.err},
				croner:    croner,
				publisher: &objectInputPublisher{},
				log:       logger.VoidLogger(),
				data:      objectInputData{fn: &cqrs.Function{ID: fn.ID, Slug: fn.Slug, Name: fn.Name, Config: conf}},
			}
			s.config.EventStream.Service.Set(objectInputTopic{})

			tick := cron.CronItem{
				ID:              ulid.MustNew(ulid.Timestamp(time.Now().Truncate(time.Minute)), ulid.DefaultEntropy()),
				FunctionID:      fn.ID,
				FunctionVersion: fn.FunctionVersion,
				Expression:      expr,
				Op:              enums.CronOpProcess,
			}
			payload, err := json.Marshal(tick)
			require.NoError(t, err)

			err = s.handleCron(t.Context(), queue.Item{Kind: queue.KindCron, Payload: json.RawMessage(payload)})
			if tt.retried {
				require.ErrorIs(t, err, tt.err)
				require.Empty(t, croner.from)
				return
			}
			require.NoError(t, err)
			require.Len(t, croner.from, 1, "the next tick must be scheduled")
			require.Equal(t, tick.ID, croner.from[0].ID)
		})
	}
}
