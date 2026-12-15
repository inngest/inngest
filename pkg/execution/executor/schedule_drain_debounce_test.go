package executor

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/execution"
	"github.com/inngest/inngest/pkg/execution/debounce"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/inngest/inngest/pkg/logger"
	telemetrytrace "github.com/inngest/inngest/pkg/telemetry/trace"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func TestScheduleDrainingSkipsBeforeDebounce(t *testing.T) {
	past := time.Now().Add(-time.Minute)
	future := time.Now().Add(time.Hour)

	for _, tc := range []struct {
		name          string
		drainedAt     *time.Time
		pausedAt      *time.Time
		wantErr       error
		wantDebounced bool
		wantSkip      enums.SkipReason
	}{
		{name: "not draining", wantErr: ErrFunctionDebounced, wantDebounced: true},
		{name: "draining", drainedAt: &past, wantErr: ErrFunctionSkipped, wantSkip: enums.SkipReasonFunctionDrained},
		{name: "drain scheduled in the future", drainedAt: &future, wantErr: ErrFunctionDebounced, wantDebounced: true},
		// Pausing still debounces; the pause is applied when the debounce fires.
		{name: "paused", pausedAt: &past, wantErr: ErrFunctionDebounced, wantDebounced: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			debouncer := &recordingDebouncer{}
			listener := &skipReasonLifecycle{skipped: make(chan enums.SkipReason, 1)}

			e := &executor{
				log:               logger.From(context.Background()),
				tracerProvider:    newRecordingTracerProvider(),
				conditionalTracer: telemetrytrace.NoopConditionalTracer(),
				evtLifecycles:     []execution.EventLifecycleListener{listener},
				debouncer:         debouncer,
			}

			eventID := ulid.Make()
			req := execution.ScheduleRequest{
				AccountID:   uuid.New(),
				WorkspaceID: uuid.New(),
				AppID:       uuid.New(),
				Function: inngest.Function{
					ID:              uuid.New(),
					FunctionVersion: 1,
					Name:            "Debounced fn",
					Debounce:        &inngest.Debounce{Period: "10s"},
				},
				DrainedAt:        tc.drainedAt,
				FunctionPausedAt: tc.pausedAt,
				Events: []event.TrackedEvent{
					event.InternalEvent{
						ID: eventID,
						Event: event.Event{
							ID:        eventID.String(),
							Name:      "test/schedule",
							Timestamp: time.Now().UnixMilli(),
							Data:      map[string]any{},
						},
					},
				},
			}

			_, _, err := e.schedule(context.Background(), req, ulid.Make(), "test-key", false, nil)
			require.ErrorIs(t, err, tc.wantErr)
			require.Equal(t, tc.wantDebounced, debouncer.called)
			if tc.wantSkip == enums.SkipReasonNone {
				return
			}

			// Event lifecycle listeners run asynchronously.
			select {
			case reason := <-listener.skipped:
				require.Equal(t, tc.wantSkip, reason)
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for skip lifecycle")
			}
		})
	}
}

type recordingDebouncer struct {
	debounce.Debouncer

	called bool
}

func (d *recordingDebouncer) Debounce(context.Context, debounce.DebounceItem, inngest.Function) (*ulid.ULID, error) {
	d.called = true
	id := ulid.Make()
	return &id, nil
}

type skipReasonLifecycle struct {
	execution.NoopEventLifecycleListener

	skipped chan enums.SkipReason
}

func (l *skipReasonLifecycle) OnFunctionSkipped(_ context.Context, _ execution.ScheduleRequest, _ sv2.Metadata, reason enums.SkipReason) {
	l.skipped <- reason
}
