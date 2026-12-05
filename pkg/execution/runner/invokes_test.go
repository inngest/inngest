package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/cqrs"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/execution"
	"github.com/inngest/inngest/pkg/execution/pauses"
	"github.com/inngest/inngest/pkg/execution/state"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/pubsub"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

type invokeFinishExecutor struct {
	execution.Executor
	err error
}

func (e invokeFinishExecutor) HandleInvokeFinish(context.Context, event.TrackedEvent) error {
	return e.err
}

type noopCQRS struct {
	cqrs.Manager
}

func (noopCQRS) InsertEvent(context.Context, cqrs.Event) error {
	return nil
}

func (noopCQRS) Functions(context.Context) ([]inngest.Function, error) {
	return nil, nil
}

func (noopCQRS) FunctionsByTrigger(context.Context, string) ([]inngest.Function, error) {
	return nil, nil
}

type noopPauseManager struct {
	pauses.Manager
}

func (noopPauseManager) IndexExists(context.Context, pauses.Index) (bool, error) {
	return false, nil
}

func TestHandleMessageInvokeNotFoundErrors(t *testing.T) {
	boom := errors.New("boom")

	tests := []struct {
		name    string
		err     error
		wantErr error
	}{
		{name: "invoke pause not found is swallowed", err: state.ErrInvokePauseNotFound},
		{name: "pause not found is swallowed", err: state.ErrPauseNotFound},
		{name: "wrapped run not found is swallowed", err: fmt.Errorf("resume failed: %w", state.ErrRunNotFound)},
		{name: "unknown error is returned", err: boom, wantErr: boom},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &svc{
				cqrs:     noopCQRS{},
				data:     noopCQRS{},
				pm:       noopPauseManager{},
				executor: invokeFinishExecutor{err: tt.err},
				log:      logger.StdlibLogger(context.Background()),
			}

			evt := event.NewBaseTrackedEventWithID(event.Event{
				Name: "inngest/function.finished",
				Data: map[string]any{
					"correlation_id": ulid.Make().String(),
				},
			}, ulid.Make())
			raw, err := json.Marshal(evt)
			require.NoError(t, err)

			err = s.handleMessage(context.Background(), pubsub.Message{
				Name:      event.EventReceivedName,
				Data:      string(raw),
				Timestamp: time.Now(),
			})
			if tt.wantErr == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, tt.wantErr)
		})
	}
}
