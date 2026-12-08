package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/cqrs"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/execution"
	"github.com/inngest/inngest/pkg/execution/pauses"
	"github.com/inngest/inngest/pkg/execution/state"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/pubsub"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

type invokeFinishErrExecutor struct {
	execution.Executor
	err error
}

func (e invokeFinishErrExecutor) HandleInvokeFinish(context.Context, event.TrackedEvent) error {
	return e.err
}

type noopRunnerCQRS struct {
	cqrs.Manager
}

func (noopRunnerCQRS) InsertEvent(context.Context, cqrs.Event) error {
	return nil
}

func (noopRunnerCQRS) FunctionsByTrigger(context.Context, string) ([]inngest.Function, error) {
	return nil, nil
}

type noopPauseManager struct {
	pauses.Manager
}

func (noopPauseManager) IndexExists(context.Context, pauses.Index) (bool, error) {
	return false, nil
}

func TestHandleMessageInvokeFinishErrors(t *testing.T) {
	boom := errors.New("boom")

	tests := []struct {
		name    string
		err     error
		wantErr error
	}{
		{name: "nil error", err: nil},
		{name: "invoke pause not found", err: state.ErrInvokePauseNotFound},
		{name: "wrapped invoke pause not found", err: fmt.Errorf("wrapped: %w", state.ErrInvokePauseNotFound)},
		{name: "pause not found", err: state.ErrPauseNotFound},
		{name: "wrapped pause not found", err: fmt.Errorf("wrapped: %w", state.ErrPauseNotFound)},
		{name: "run not found", err: state.ErrRunNotFound},
		{name: "wrapped run not found", err: fmt.Errorf("error consuming pause: %w", state.ErrRunNotFound)},
		{name: "metadata not found", err: sv2.ErrMetadataNotFound},
		{name: "unknown error is returned", err: boom, wantErr: boom},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tracked := event.NewBaseTrackedEventWithID(event.Event{
				ID:   ulid.Make().String(),
				Name: event.FnFinishedName,
				Data: map[string]any{
					consts.InvokeCorrelationId: ulid.Make().String() + ".invoke-step",
				},
			}, ulid.Make())

			byt, err := json.Marshal(tracked)
			require.NoError(t, err)

			s := &svc{
				cqrs:     noopRunnerCQRS{},
				data:     noopRunnerCQRS{},
				executor: invokeFinishErrExecutor{err: tt.err},
				pm:       noopPauseManager{},
				log:      logger.StdlibLogger(context.Background()),
			}

			err = s.handleMessage(context.Background(), pubsub.Message{
				Name: event.EventReceivedName,
				Data: string(byt),
			})
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
