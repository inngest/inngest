package executor

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/execution"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/execution/state"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/inngest/inngest/pkg/logger"
	telemetrytrace "github.com/inngest/inngest/pkg/telemetry/trace"
	"github.com/inngest/inngest/pkg/tracing"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func TestScheduleQueueRoutingErrorKeepsState(t *testing.T) {
	tests := []struct {
		name             string
		enqueueErr       error
		createErr        error
		wantStateExisted bool
		checkOwner       bool
		existingOwner    bool
		admissionEnabled bool
	}{
		{
			name:             "shard not found keeps state created by this call",
			enqueueErr:       queue.ErrQueueShardNotFound,
			wantStateExisted: false,
		},
		{
			name:             "shard not found keeps state that already existed",
			enqueueErr:       queue.ErrQueueShardNotFound,
			createErr:        state.ErrIdentifierExists,
			wantStateExisted: true,
		},
		{
			name:             "shard unavailable keeps state created by this call",
			enqueueErr:       queue.ErrQueueShardUnavailable,
			wantStateExisted: false,
		},
		{
			name:             "shard unavailable keeps state that already existed",
			enqueueErr:       queue.ErrQueueShardUnavailable,
			createErr:        state.ErrIdentifierExists,
			wantStateExisted: true,
		},
		{
			name:       "retry after ownership is enabled keeps legacy run",
			enqueueErr: queue.ErrQueueShardUnavailable,
			createErr:  state.ErrIdentifierExists, wantStateExisted: true,
			checkOwner: true, admissionEnabled: true,
		},
		{
			name:       "retry after ownership is disabled keeps owned run",
			enqueueErr: queue.ErrQueueShardUnavailable,
			createErr:  state.ErrIdentifierExists, wantStateExisted: true,
			checkOwner: true, existingOwner: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runService := &queueRoutingRunService{createErr: tt.createErr}
			var queued queue.Item
			e := &executor{
				log: logger.VoidLogger(),
				queue: queueRoutingErrorQueue{
					err:  tt.enqueueErr,
					item: &queued,
				},
				smv2:                      runService,
				tracerProvider:            tracing.NewNoopTracerProvider(),
				conditionalTracer:         telemetrytrace.NoopConditionalTracer(),
				durableSemaphoreOwnership: func(context.Context, uuid.UUID) bool { return tt.admissionEnabled },
			}

			eventID := ulid.Make()
			runID := ulid.Make()
			req := execution.ScheduleRequest{
				AccountID:   uuid.New(),
				WorkspaceID: uuid.New(),
				AppID:       uuid.New(),
				Function: inngest.Function{
					ID:              uuid.New(),
					FunctionVersion: 1,
					Name:            "Queue routing test",
				},
				Events: []event.TrackedEvent{
					event.InternalEvent{
						ID: eventID,
						Event: event.Event{
							ID:        eventID.String(),
							Name:      "test/routing",
							Timestamp: time.Now().UnixMilli(),
							Data:      map[string]any{},
						},
					},
				},
			}

			if tt.checkOwner {
				req.Function.Concurrency = &inngest.ConcurrencyLimits{Fn: []inngest.FnConcurrency{{Limit: 1}}}
				runService.overrideOwner = true
				if tt.existingOwner {
					owner := constraintapi.RunSemaphoreOwner(runID)
					runService.owner = &owner
				}
			}
			_, _, err := e.schedule(context.Background(), req, runID, "test-key", false, nil)
			require.Error(t, err)
			require.ErrorIs(t, err, tt.enqueueErr)

			var routingErr *ScheduleQueueRoutingError
			require.ErrorAs(t, err, &routingErr)
			require.Equal(t, tt.wantStateExisted, routingErr.StateExisted)
			require.Equal(t, eventID, routingErr.EventInternalID)
			require.Equal(t, runID, routingErr.ID.RunID)
			require.Equal(t, req.Function.ID, routingErr.ID.FunctionID)
			require.Equal(t, req.AccountID, routingErr.ID.Tenant.AccountID)

			require.Empty(t, runService.deleted)
			if tt.checkOwner {
				require.Equal(t, runService.owner, queued.SemaphoreOwner)
			}
		})
	}
}

type queueRoutingErrorQueue struct {
	queue.Queue
	err  error
	item *queue.Item
}

func (q queueRoutingErrorQueue) Enqueue(_ context.Context, item queue.Item, _ time.Time, _ queue.EnqueueOpts) error {
	if q.item != nil {
		*q.item = item
	}
	return q.err
}

type queueRoutingRunService struct {
	sv2.RunService
	createErr     error
	deleted       []sv2.ID
	metadata      sv2.Metadata
	overrideOwner bool
	owner         *constraintapi.SemaphoreOwner
}

func (r *queueRoutingRunService) Create(_ context.Context, s sv2.CreateState) (sv2.State, error) {
	r.metadata = s.Metadata
	if r.overrideOwner {
		r.metadata.Config.SemaphoreOwner = r.owner
	}
	return sv2.State{Metadata: r.metadata}, r.createErr
}

func (r *queueRoutingRunService) LoadMetadata(context.Context, sv2.ID, ...sv2.LoadMetadataOption) (sv2.Metadata, error) {
	return r.metadata, nil
}

func (r *queueRoutingRunService) Delete(_ context.Context, id sv2.ID, _ ...sv2.DeleteOption) error {
	r.deleted = append(r.deleted, id)
	return nil
}

func TestDeleteStateOnFinalRoutingError(t *testing.T) {
	maxAttempts := 3
	routingErr := &ScheduleQueueRoutingError{
		ID: sv2.ID{
			RunID:      ulid.Make(),
			FunctionID: uuid.New(),
			Tenant: sv2.Tenant{
				AppID:     uuid.New(),
				EnvID:     uuid.New(),
				AccountID: uuid.New(),
			},
		},
		Err: queue.ErrQueueShardNotFound,
	}

	tests := []struct {
		name       string
		attempt    int
		err        error
		wantDelete bool
	}{
		{
			name:    "keeps state when the queue retries the job",
			attempt: 0,
			err:     routingErr,
		},
		{
			name:       "deletes state on the last attempt",
			attempt:    maxAttempts - 1,
			err:        routingErr,
			wantDelete: true,
		},
		{
			name:    "keeps state for other errors on the last attempt",
			attempt: maxAttempts - 1,
			err:     queue.ErrQueueShardNotFound,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mgr := &routingDeleteStateManager{}
			s := &Service{state: mgr}
			item := queue.Item{
				Attempt:     tt.attempt,
				MaxAttempts: &maxAttempts,
			}

			s.deleteStateOnFinalRoutingError(context.Background(), item, fmt.Errorf("wrapped: %w", tt.err))

			if !tt.wantDelete {
				require.Empty(t, mgr.deleted)
				return
			}
			require.Len(t, mgr.deleted, 1)
			require.Equal(t, routingErr.ID, sv2.IDFromV1(mgr.deleted[0]))
		})
	}
}

type routingDeleteStateManager struct {
	state.Manager
	deleted []state.Identifier
}

func (m *routingDeleteStateManager) Delete(_ context.Context, i state.Identifier, _ ...state.DeleteOption) error {
	m.deleted = append(m.deleted, i)
	return nil
}
