package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/execution"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/execution/state"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/oklog/ulid/v2"
)

func newRunValidator(
	e *executor,
	f *inngest.Function,
	md sv2.Metadata,
	evts []json.RawMessage,
	item queue.Item,
) *runValidator {
	return &runValidator{
		item: item,
		md:   md,
		f:    f,
		e:    e,
		evts: evts,
	}
}

// runValidator runs checks when executing a queue item for the executor.
type runValidator struct {
	item queue.Item
	md   sv2.Metadata
	f    *inngest.Function
	evts []json.RawMessage

	// stopWithoutRetry prevents
	stopWithoutRetry bool

	e *executor
}

func (r *runValidator) validate(ctx context.Context) error {
	chain := []func(ctx context.Context) error{
		r.checkStepLimit,
		r.checkInboxStateSize,
		r.checkStartTimeout,
		r.checkFinishTimeout,
	}

	for _, step := range chain {
		if err := step(ctx); err != nil {
			return err
		}
	}

	return nil
}

func (r *runValidator) checkStepLimit(ctx context.Context) error {
	var limit int

	if r.e.steplimit != nil {
		limit = r.e.steplimit(r.md.ID)
	}

	if limit == 0 {
		limit = consts.DefaultMaxStepLimit
	}
	if limit > consts.AbsoluteMaxStepLimit {
		return fmt.Errorf("%d is greater than the absolute step limit of %d", limit, consts.AbsoluteMaxStepLimit)
	}

	if limit > 0 && r.md.Metrics.StepCount >= limit {
		return r.overflow(ctx, state.StandardError{
			Error:   state.ErrFunctionOverflowed.Error(),
			Name:    state.InngestErrFunctionOverflowed,
			Message: fmt.Sprintf("The function run exceeded the step limit of %d steps.", limit),
		}, "validation-step-limit-reached")
	}

	return nil
}

// checkInboxStateSize ends the run if the call was queued by an inbox message
// that did not fit in the run's state, with the error a step output that does
// not fit gets.
func (r *runValidator) checkInboxStateSize(ctx context.Context) error {
	if r.stopWithoutRetry || r.item.Metadata[inboxOverflowKey] != inboxOverflowState {
		return nil
	}

	size := consts.DefaultMaxStateSizeLimit
	if r.e.stateSizeLimit != nil {
		if configured := r.e.stateSizeLimit(r.md.ID); configured != 0 {
			size = configured
		}
	}

	return r.overflow(ctx, state.StandardError{
		Error:   state.ErrStateOverflowed.Error(),
		Name:    state.InngestErrStateOverflowed,
		Message: fmt.Sprintf("The function run exceeded the state size limit of %d bytes.", size),
	}, "validation-state-size-reached")
}

// overflow finishes the run with err and stops it from running.
func (r *runValidator) overflow(ctx context.Context, err state.StandardError, reason string) error {
	l := logger.StdlibLogger(ctx).With(
		"run_id", r.md.ID.RunID.String(),
		"workflow_id", r.md.ID.FunctionID.String(),
	)

	// Create a new driver response to map as the function finished error.
	resp := state.DriverResponse{}

	gracefulErr := err.Serialize(execution.StateErrorKey)

	resp.Err = &gracefulErr
	resp.SetFinal()

	// This is the function result.
	if err := r.e.Finalize(ctx, execution.FinalizeOpts{
		Metadata: r.md,
		Response: execution.FinalizeResponse{
			Type:           execution.FinalizeResponseDriver,
			DriverResponse: resp, // contains the error.
		},
		Optional: execution.FinalizeOptional{
			FnSlug:      r.f.GetSlug(),
			InputEvents: r.evts,
			Reason:      reason,
		},
	}); err != nil {
		if errors.Is(err, errSemaphoreRelease) {
			return err
		}
		l.ReportError(err, "error running finish handler")
	}

	// Can be reached multiple times for parallel discovery steps
	for _, e := range r.e.lifecycles {
		go e.OnFunctionFinished(context.WithoutCancel(ctx), r.md, r.item, r.evts, resp)
	}

	// Stop the function from running, but don't return an error as we don't
	// want the step to retry.
	r.stopWithoutRetry = true

	return nil
}

func (r *runValidator) checkStartTimeout(ctx context.Context) error {
	// The duration is nil if the timeout is empty or unparseable, which functions
	// synced before these were validated may still have.  Treat those as unset, as
	// panicking here would retry the queue item forever.
	var timeout *time.Duration
	if r.f.Timeouts != nil {
		timeout = r.f.Timeouts.StartDuration()
	}

	if timeout != nil && *timeout > 0 {
		since := time.Since(ulid.Time(r.md.ID.RunID.Time()))
		if since > *timeout && r.md.Config.StartedAt.IsZero() {
			logger.StdlibLogger(ctx).Debug("start timeout reached", "run_id", r.md.ID.RunID.String())
			if err := r.e.Cancel(ctx, r.md.ID, execution.CancelRequest{}); err != nil {
				return err
			}
			// Stop the function from running, but don't return an error as we don't
			// want the step to retry.
			r.stopWithoutRetry = true
		}
	}
	return nil
}

func (r *runValidator) checkFinishTimeout(ctx context.Context) error {
	// As with the start timeout, empty or unparseable values are treated as unset.
	var timeout *time.Duration
	if r.f.Timeouts != nil {
		timeout = r.f.Timeouts.FinishDuration()
	}

	if timeout != nil && *timeout > 0 {
		started := r.md.Config.StartedAt

		if started.IsZero() || started.Unix() == 0 || time.Since(started) <= *timeout {
			return nil
		}
		logger.StdlibLogger(ctx).Info(
			"finish timeout reached",
			"run_id", r.md.ID.RunID,
			"started_at", started.UTC(),
			"timeout", r.f.Timeouts.Finish,
			"since", time.Since(started).String(),
		)
		if err := r.e.Cancel(ctx, r.md.ID, execution.CancelRequest{}); err != nil {
			return err
		}
		// Stop the function from running, but don't return an error as we don't
		// want the step to retry.
		r.stopWithoutRetry = true
	}
	return nil
}
