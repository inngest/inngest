package executor

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/config"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/cqrs"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/execution"
	"github.com/inngest/inngest/pkg/execution/batch"
	"github.com/inngest/inngest/pkg/execution/cancellation"
	"github.com/inngest/inngest/pkg/execution/cron"
	"github.com/inngest/inngest/pkg/execution/debounce"
	"github.com/inngest/inngest/pkg/execution/loops"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/execution/state"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/expressions"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/pubsub"
	"github.com/inngest/inngest/pkg/run"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
	itrace "github.com/inngest/inngest/pkg/telemetry/trace"
	"github.com/oklog/ulid/v2"
	"github.com/redis/rueidis"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	"golang.org/x/sync/errgroup"
)

type Opt func(s *Service)

func WithExecutionManager(l cqrs.Manager) func(s *Service) {
	return func(s *Service) {
		s.data = l
	}
}

func WithState(sm sv2.RunService) func(s *Service) {
	return func(s *Service) {
		s.state = sm
	}
}

func WithServiceExecutor(exec execution.Executor) func(s *Service) {
	return func(s *Service) {
		s.exec = exec
	}
}

func WithExecutorOpts(opts ...ExecutorOpt) func(s *Service) {
	return func(s *Service) {
		s.opts = opts
	}
}

func WithServiceQueueProcessor(qp queue.QueueProcessor) func(s *Service) {
	return func(s *Service) {
		s.queueProcessor = qp
		s.queue = qp.Queue()
	}
}

func WithServiceDebouncer(d debounce.Debouncer) func(s *Service) {
	return func(s *Service) {
		s.debouncer = d
	}
}

func WithServiceBatcher(b batch.BatchManager) func(s *Service) {
	return func(s *Service) {
		s.batcher = b
	}
}

func WithServiceCroner(c cron.CronManager) func(s *Service) {
	return func(s *Service) {
		s.croner = c
	}
}

func WithServiceLogger(l logger.Logger) func(s *Service) {
	return func(s *Service) {
		s.log = l
	}
}

func WithServiceShardRegistry(shards queue.ShardRegistry) func(s *Service) {
	return func(s *Service) {
		s.shards = shards
	}
}

func WithServicePublisher(p pubsub.Publisher) func(*Service) {
	return func(s *Service) {
		s.publisher = p
	}
}

// NewService creates the service that runs the jobs on the queue.  it sets
// the finalizer of the executor, which publishes the events of finished runs
// with the publisher of WithServicePublisher.
func NewService(c config.Config, opts ...Opt) (*Service, error) {
	s := &Service{
		config: c,
		log:    logger.StdlibLogger(context.Background()),
	}
	for _, o := range opts {
		o(s)
	}

	switch {
	case s.shards == nil:
		return nil, errors.New("shard registry must be provided for executor service")
	case s.queueProcessor == nil, s.queue == nil:
		return nil, errors.New("queue processor must be provided for executor service")
	case s.state == nil:
		return nil, errors.New("state must be provided for executor service")
	case s.exec == nil:
		return nil, errors.New("executor must be provided for executor service")
	case s.publisher == nil:
		return nil, errors.New("publisher must be provided for executor service")
	}

	s.exec.SetFinalizer(s.finishHandler())
	return s, nil
}

// Service runs the jobs that the queue holds, such as steps, pause timeouts,
// debounces, batches, cancellations, and crons.
type Service struct {
	config config.Config
	// data provides an interface for data access
	data cqrs.Manager
	// state allows us to record step results
	state sv2.RunService
	// queue allows us to enqueue next steps.
	queue queue.Queue
	// queueProcessor owns queue worker lifecycle.
	queueProcessor queue.QueueProcessor
	// exec runs the specific actions.
	exec      execution.Executor
	debouncer debounce.Debouncer
	batcher   batch.BatchManager
	croner    cron.CronManager
	log       logger.Logger

	wg sync.WaitGroup

	opts   []ExecutorOpt
	shards queue.ShardRegistry

	publisher pubsub.Publisher
}

func (s *Service) Executor() execution.Executor {
	return s.exec
}

// finishHandler publishes the events of a finished run.
func (s *Service) finishHandler() func(context.Context, sv2.ID, []event.Event) error {
	topicName := s.config.EventStream.Service.Concrete.TopicName()

	return func(ctx context.Context, id sv2.ID, events []event.Event) error {
		eg := errgroup.Group{}

		for _, e := range events {
			evt := e
			eg.Go(func() error {
				trackedEvent := event.NewBaseTrackedEvent(evt, nil)
				byt, err := json.Marshal(trackedEvent)
				if err != nil {
					return fmt.Errorf("error marshalling event: %w", err)
				}

				carrier := itrace.NewTraceCarrier()
				itrace.UserTracer().Propagator().Inject(ctx, propagation.MapCarrier(carrier.Context))

				err = s.publisher.Publish(
					ctx,
					topicName,
					pubsub.Message{
						Name:      event.EventReceivedName,
						Data:      string(byt),
						Timestamp: trackedEvent.GetEvent().Time(),
						Metadata: map[string]any{
							consts.OtelPropagationKey: carrier,
						},
					},
				)
				if err != nil {
					return fmt.Errorf("error publishing event: %w", err)
				}
				return nil
			})
		}

		return eg.Wait()
	}
}

// Decide if the given `err` is an unexpected run error or part of the usual
// flow. The return value of handling queue items can sometimes return errors in
// order to trigger retries, but it's not actually an error of the system that
// should be logged or cause issue.
func (s *Service) isUnexpectedRunError(err error) bool {
	if err == nil {
		return false
	}

	if err.Error() == "NonRetriableError" {
		return false
	}

	if errors.Is(err, ErrHandledStepError) {
		return false
	}

	if queue.IsAlwaysRetryable(err) {
		return false
	}

	return true
}

// Run runs the jobs on the queue until ctx is done.
func (s *Service) Run(ctx context.Context) error {
	s.log.Info("subscribing to function queue")
	return s.queueProcessor.Run(logger.WithStdlib(ctx, s.log), func(ctx context.Context, info queue.RunInfo, item queue.Item) (queue.RunResult, error) {
		// Don't stop the service on errors.
		s.wg.Add(1)
		defer s.wg.Done()

		item.RunInfo = &info

		var (
			err          error
			continuation bool
		)

		switch item.Kind {
		case queue.KindStart, queue.KindEdge, queue.KindSleep, queue.KindEdgeError:
			continuation, err = s.handleQueueItem(ctx, item)
		case queue.KindFinalize:
			_, err = s.exec.Execute(ctx, item.Identifier, item, inngest.Edge{})
		case queue.KindPause:
			err = s.handlePauseTimeout(ctx, item)
		case queue.KindDebounce:
			err = s.handleDebounce(ctx, item)
		case queue.KindScheduleBatch:
			err = s.handleScheduledBatch(ctx, item)
		case queue.KindCancel:
			err = s.handleCancel(ctx, item)
		case queue.KindCronSync:
			err = s.handleCronSync(ctx, item)
		case queue.KindCron:
			err = s.handleCron(ctx, item)
		case queue.KindCronHealthCheck:
			err = s.handleCronHealthCheck(ctx, item)
		case queue.KindFunctionPause, queue.KindFunctionUnpause:
			// NOOP:
			// Function pausing and unpausing is not implemented in the dev server.
		case queue.KindJobPromote:
			err = s.handleJobPromote(ctx, item)
		case queue.KindLoopTick, queue.KindLoopWake, queue.KindLoopInbox:
			err = s.handleLoopInput(ctx, item)
		case queue.KindLoopExpire:
			err = s.handleLoopExpire(ctx, item)
		case queue.KindLoopSubscriptionExpire:
			err = s.handleLoopSubscriptionExpire(ctx, item)
		default:
			err = fmt.Errorf("unknown payload type: %T", item.Payload)
		}

		if s.isUnexpectedRunError(err) {
			s.log.Error("error handling queue item", "error", err, "item_kind", item.Kind)
		}

		return queue.RunResult{
			ScheduledImmediateJob: continuation,
		}, err
	})
}

// Stop closes the lifecycle listeners of the executor and waits for the jobs
// that are running.  call it after Run returns.
func (s *Service) Stop(ctx context.Context) error {
	s.exec.CloseLifecycleListeners(ctx)

	// Wait for all in-flight queue runs to finish
	s.wg.Wait()
	return nil
}

func (s *Service) handleQueueItem(ctx context.Context, item queue.Item) (bool, error) {
	payload, err := queue.GetEdge(item)
	if err != nil {
		return false, fmt.Errorf("unable to get edge from queue item: %w", err)
	}
	edge := payload.Edge

	resp, err := s.exec.Execute(ctx, item.Identifier, item, edge)
	// Check if the execution is cancelled, and if so finalize and terminate early.
	// This prevents steps from scheduling children.
	if errors.Is(err, state.ErrFunctionCancelled) {
		return false, nil
	}

	if errors.Is(err, state.ErrFunctionPaused) {
		return false, queue.AlwaysRetryError(err)
	}

	if errors.Is(err, ErrHandledStepError) {
		// Retry any next steps.
		return false, err
	}

	if err != nil || (resp != nil && resp.Err != nil) {
		// Accordingly, we check if the driver's response is retryable here;
		// this will let us know whether we can re-enqueue.
		//
		// If the error did not come from the response (which is likely the case here)
		// and is likely a system error we should skip checking if the response is
		// retryable and always retry.
		if resp != nil && resp.Err != nil && !resp.Retryable() {
			return false, nil
		}

		// If the error is not of type response error, we assume the step is
		// always retryable.
		if resp == nil || err != nil {
			if !queue.ShouldRetry(err, item.Attempt, item.GetMaxAttempts()) {
				// The queue is about to permanently fail this job.
				if ferr := s.exec.FinalizePermanentlyFailedRun(ctx, item, resp, err); ferr != nil {
					// Keep the job queued, otherwise nothing is left to drive
					// the run.  This doesn't use up an attempt.
					return false, queue.AlwaysRetryError(errors.Join(err, ferr))
				}
			}
			return false, err
		}

		// Always retry; non-retryable is covered above.
		return false, fmt.Errorf("%s", resp.Error())
	}

	if resp != nil && len(resp.Generator) > 0 {
		return true, nil
	}

	return false, nil
}

func (s *Service) handlePauseTimeout(ctx context.Context, item queue.Item) error {
	l := s.log.With("run_id", item.Identifier.RunID.String())

	pauseTimeout, ok := item.Payload.(queue.PayloadPauseTimeout)
	if !ok {
		return fmt.Errorf("unable to get pause timeout from queue item: %T", item.Payload)
	}

	r := execution.ResumeRequest{
		IsTimeout:      true,
		IdempotencyKey: *item.JobID,
	}

	// If the pause timeout is for an invocation, store an error to cause the
	// step to fail.
	if pauseTimeout.Pause.GetOpcode() == enums.OpcodeInvokeFunction {
		r.SetInvokeTimeoutError()
	}

	l.Debug("resuming timed out step")

	return s.exec.ResumePauseTimeout(ctx, pauseTimeout.Pause, r)
}

// handleScheduledBatch checks for
func (s *Service) handleScheduledBatch(ctx context.Context, item queue.Item) error {
	opts := batch.ScheduleBatchOpts{}
	if err := json.Unmarshal(item.Payload.(json.RawMessage), &opts); err != nil {
		return err
	}

	batchID := opts.BatchID

	status, err := s.batcher.StartExecution(ctx, opts.AccountID, opts.FunctionID, batchID, opts.BatchPointer)
	if err != nil {
		return err
	}
	if status == enums.BatchStatusAbsent.String() {
		// just attempt clean up, don't care about the result
		_, _ = s.batcher.DeleteKeys(ctx, opts.AccountID, opts.FunctionID, batchID)
		return nil
	}

	fn, err := s.findFunctionByID(ctx, opts.FunctionID)
	if err != nil {
		return err
	}

	if err := s.exec.RetrieveAndScheduleBatch(ctx, *fn, batch.ScheduleBatchPayload{
		BatchID:         batchID,
		BatchPointer:    opts.BatchPointer,
		AccountID:       item.Identifier.AccountID,
		WorkspaceID:     item.Identifier.WorkspaceID,
		AppID:           item.Identifier.AppID,
		FunctionID:      item.Identifier.WorkflowID,
		FunctionVersion: fn.FunctionVersion,
	}, nil); err != nil {
		return fmt.Errorf("could not retrieve and schedule batch items: %w", err)
	}

	return nil
}

func (s *Service) handleDebounce(ctx context.Context, item queue.Item) error {
	d := debounce.DebouncePayload{}
	if err := json.Unmarshal(item.Payload.(json.RawMessage), &d); err != nil {
		return fmt.Errorf("error unmarshalling debounce payload: %w", err)
	}

	all, err := s.data.Functions(ctx)
	if err != nil {
		return err
	}

	for _, f := range all {
		if f.ID == d.FunctionID {
			scope := queue.Scope{
				AccountID:  d.AccountID,
				EnvID:      d.WorkspaceID,
				FunctionID: d.FunctionID,
			}
			di, err := s.debouncer.GetDebounceItem(ctx, scope, d.DebounceID)
			if err != nil {
				if errors.Is(err, debounce.ErrDebounceNotFound) {
					// This is expected after migrating items to a new primary cluster
					s.log.Info("debounce not found during timeout job, skipping",
						"fn_id", d.FunctionID.String(),
						"debounce_id", d.DebounceID.String(),
					)
					continue
				}

				return err
			}

			if err := s.debouncer.StartExecution(ctx, *di, f, d.DebounceID); err != nil {
				if errors.Is(err, debounce.ErrDebounceMigrating) {
					// This should rarely happen, but it's possible for another Debounce() that will migrate an existing debounce to come in
					// at the same time as we're starting the timeout. GetDebounceItem() does not perform an atomic swap, so
					// the debounce may already be gone as soon as we reach StartExecution().
					s.log.Warn("debounce raced by a migration, skipping",
						"fn_id", d.FunctionID.String(),
						"debounce_id", d.DebounceID.String(),
					)
					continue
				}
				return err
			}

			ctx, span := run.NewSpan(ctx,
				run.WithScope(consts.OtelScopeDebounce),
				run.WithName(consts.OtelSpanDebounce),
				run.WithSpanAttributes(
					attribute.String(consts.OtelSysAccountID, item.Identifier.AccountID.String()),
					attribute.String(consts.OtelSysWorkspaceID, item.Identifier.WorkspaceID.String()),
					attribute.String(consts.OtelSysAppID, item.Identifier.AppID.String()),
					attribute.String(consts.OtelSysFunctionID, item.Identifier.WorkflowID.String()),
					attribute.Bool(consts.OtelSysDebounceTimeout, true),
				),
			)
			defer span.End()

			_, md, err := s.exec.Schedule(ctx, execution.ScheduleRequest{
				Function:         f,
				AccountID:        di.AccountID,
				WorkspaceID:      di.WorkspaceID,
				AppID:            di.AppID,
				AppName:          di.AppName,
				Events:           []event.TrackedEvent{di},
				PreventDebounce:  true,
				PreventRateLimit: true, // Rate limit was already enforced for this
				FunctionPausedAt: di.FunctionPausedAt,
			})

			metrics.IncrExecutorScheduleCount(ctx, metrics.CounterOpt{
				PkgName: pkgName,
				Tags: map[string]any{
					"type":   "debounce",
					"status": ScheduleStatus(err),
				},
			})

			if err != nil {
				span.SetAttributes(attribute.Bool(consts.OtelSysStepDelete, true))

				// If no run was scheduled, clean up debounce item
				if errors.Is(err, state.ErrIdentifierExists) ||
					errors.Is(err, ErrFunctionSkipped) ||
					errors.Is(err, ErrFunctionSkippedIdempotency) {
					if err := s.debouncer.DeleteDebounceItem(ctx, scope, d.DebounceID, *di); err != nil {
						logger.StdlibLogger(ctx).ReportError(err, "error deleting debounce item")
					}

					continue
				}
				s.deleteStateOnFinalRoutingError(ctx, item, err)
				return err
			}

			if md != nil {
				span.SetAttributes(attribute.String(consts.OtelAttrSDKRunID, md.ID.RunID.String()))
			}

			if err := s.debouncer.DeleteDebounceItem(ctx, scope, d.DebounceID, *di); err != nil {
				logger.StdlibLogger(ctx).ReportError(err, "error deleting debounce item")
			}
		}
	}

	return nil
}

// handleCancel handles eager cancellation
//
// TODO: halt work if a user decides to cancel this cancellation
func (s *Service) handleCancel(ctx context.Context, item queue.Item) error {
	c := cqrs.Cancellation{}
	if err := json.Unmarshal(item.Payload.(json.RawMessage), &c); err != nil {
		return fmt.Errorf("error unmarshalling cancellation payload: %w", err)
	}

	switch c.Kind {
	case enums.CancellationKindStartTimeout:
		return s.handleEagerCancelStartTimeout(ctx, c, item)
	case enums.CancellationKindFinishTimeout:
		return s.handleEagerCancelFinishTimeout(ctx, c, item)
	case enums.CancellationKindRun:
		return s.handleEagerCancelRun(ctx, c)
	case enums.CancellationKindBulkRun:
		return s.handleEagerCancelBulkRun(ctx, c)
	case enums.CancellationKindBacklog:
		return s.handleEagerCancelBacklog(ctx, c)
	default:
		return fmt.Errorf("unhandled cancellation kind: %s", c.Kind)
	}
}

func (s *Service) handleEagerCancelFinishTimeout(ctx context.Context, c cqrs.Cancellation, item queue.Item) error {
	l := s.log.With(
		"kind", c.Kind.String(),
		"cancellation", c,
		"target_run_id", c.TargetID)

	runID, err := ulid.Parse(c.TargetID)
	if err != nil {
		l.Error("invalid runID provided for cancellation", "error", err)
		return fmt.Errorf("error parsing runID: %w", err)
	}

	// Get the most recent function state
	fn, err := s.findFunctionByID(ctx, c.FunctionID)
	if err != nil {
		l.Error("error finding most recent function state", "error", err.Error())
		return err
	}

	if fn.Timeouts == nil || fn.Timeouts.Finish == nil {
		// timeout was removed. do nothing
		return nil
	}

	timeout := fn.Timeouts.FinishDuration()
	if timeout == nil || *timeout <= 0 {
		// timeout was removed. do nothing
		return nil
	}

	// Get the metadata to check if the run has started.
	metadataAcctID := c.AccountID
	if metadataAcctID == uuid.Nil {
		metadataAcctID = consts.DevServerAccountID
	}
	metadata, err := s.state.LoadMetadata(ctx, sv2.ID{
		RunID:      runID,
		FunctionID: c.FunctionID,
		Tenant: sv2.Tenant{
			AccountID: metadataAcctID,
			EnvID:     c.WorkspaceID,
			AppID:     c.AppID,
		},
	}, sv2.OmitStackAndStepMetrics())
	if err != nil && sv2.IsRunNotFound(err) {
		// already gone, do nothing
		return nil
	}
	if err != nil {
		l.Error("error loading metadata for eager cancellation of finish timeout", "error", err.Error())
		return fmt.Errorf("error loading metadata for cancellation: %w", err)
	}

	jobStarteddAt := metadata.Config.StartedAt
	timeSinceStart := time.Since(jobStarteddAt)
	if timeSinceStart > *timeout {
		// cancel the run
		id := sv2.ID{
			RunID:      runID,
			FunctionID: c.FunctionID,
			Tenant: sv2.Tenant{
				AccountID: c.AccountID,
				EnvID:     c.WorkspaceID,
				AppID:     c.AppID,
			},
		}
		l.Trace("Running eager cancellation for finish timeout")
		return s.exec.Cancel(ctx, id, execution.CancelRequest{
			CancellationID: &c.ID,
		})
	}

	// timeout was extended, requeue eager cancellation.
	requeueAt := jobStarteddAt.Add(*timeout)
	// Enqueue a new job in the future for when the timeout expires to reprocess the eager cancellation.
	jobID := ""
	if item.JobID == nil {
		l.Error("item has no jobID", "item", item)
	} else {
		jobID = *item.JobID
	}
	jobID = fmt.Sprintf("%s:%s", "finish-timeout-extended", jobID)
	item.JobID = &jobID
	err = s.queue.Enqueue(ctx, item, requeueAt, queue.EnqueueOpts{})
	// Ignore if the system job was already requeued.
	if err != nil && !errors.Is(err, queue.ErrQueueItemExists) {
		return err
	}
	l.Info("re-enqueued eager cancellation of finish timeout", "requeueAt", requeueAt)
	return nil
}

func (s *Service) handleEagerCancelStartTimeout(ctx context.Context, c cqrs.Cancellation, item queue.Item) error {
	l := s.log.With(
		"kind", c.Kind.String(),
		"cancellation", c,
		"target_run_id", c.TargetID)

	runID, err := ulid.Parse(c.TargetID)
	if err != nil {
		l.Error("invalid runID provided for cancellation", "error", err)
		return fmt.Errorf("error parsing runID: %w", err)
	}
	// Get the most recent function state
	fn, err := s.findFunctionByID(ctx, c.FunctionID)
	if err != nil {
		l.Error("error finding most recent function state", "error", err.Error())
		return err
	}

	if fn.Timeouts == nil || fn.Timeouts.Start == nil {
		// timeout was removed. do nothing.
		return nil
	}

	timeout := fn.Timeouts.StartDuration()
	if timeout == nil || *timeout <= 0 {
		// timeout was removed. do nothing.
		return nil
	}

	// Get the metadata to check if the run has started.
	metadataAcctID := c.AccountID
	if metadataAcctID == uuid.Nil {
		metadataAcctID = consts.DevServerAccountID
	}
	metadata, err := s.state.LoadMetadata(ctx, sv2.ID{
		RunID:      runID,
		FunctionID: c.FunctionID,
		Tenant: sv2.Tenant{
			AccountID: metadataAcctID,
			EnvID:     c.WorkspaceID,
			AppID:     c.AppID,
		},
	}, sv2.OmitStackAndStepMetrics())
	if err != nil && sv2.IsRunNotFound(err) {
		// already gone.
		return nil
	}
	if err != nil {
		l.Error("error loading metadata for eager cancellation of start timeout", "error", err.Error())
		return fmt.Errorf("error loading metadata for cancellation: %w", err)
	}

	// start timeout does not affect already started runs.
	if !metadata.Config.StartedAt.IsZero() {
		return nil
	}
	jobEnqueuedAt := ulid.Time(runID.Time())
	timeSinceEnqueue := time.Since(jobEnqueuedAt)
	if timeSinceEnqueue > *timeout {
		id := sv2.ID{
			RunID:      runID,
			FunctionID: c.FunctionID,
			Tenant: sv2.Tenant{
				AccountID: c.AccountID,
				EnvID:     c.WorkspaceID,
				AppID:     c.AppID,
			},
		}
		l.Trace("Running eager cancellation for start timeout")
		return s.exec.Cancel(ctx, id, execution.CancelRequest{
			CancellationID: &c.ID,
		})
	}
	// timeout was extended, requeue eager cancellation.
	requeueAt := jobEnqueuedAt.Add(*timeout)
	// Enqueue a new job in the future for when the timeout expires to reprocess the eager cancellation.
	jobID := ""
	if item.JobID == nil {
		l.Error("item has no jobID", "item", item)
	} else {
		jobID = *item.JobID
	}
	jobID = fmt.Sprintf("%s:%s", "start-timeout-extended", jobID)
	item.JobID = &jobID
	err = s.queue.Enqueue(ctx, item, requeueAt, queue.EnqueueOpts{})
	// Ignore if the system job was already requeued.
	if err != nil && !errors.Is(err, queue.ErrQueueItemExists) {
		return err
	}
	l.Info("re-enqueued eager cancellation of start timeout", "requeueAt", requeueAt)
	return nil
}

func (s *Service) handleEagerCancelBacklog(ctx context.Context, c cqrs.Cancellation) error {
	l := s.log.With(
		"kind", c.Kind.String(),
		"cancellation", c,
	)

	var from time.Time
	if c.StartedAfter != nil {
		from = *c.StartedAfter
	}

	shard, err := s.shards.Resolve(ctx, queue.Scope{
		AccountID:  c.AccountID,
		EnvID:      c.WorkspaceID,
		FunctionID: c.FunctionID,
	}, c.QueueName)
	if err != nil {
		return fmt.Errorf("error selecting shard for cancellation: %w", err)
	}
	backlogOps, ok := shard.(queue.BacklogOperations)
	if !ok {
		return fmt.Errorf("queue shard %q does not support backlog reads", shard.Name())
	}

	items, err := backlogOps.ItemsByBacklog(ctx, c.TargetID, from, c.StartedBefore)
	if err != nil {
		return fmt.Errorf("error retrieving backlog iterator: %w", err)
	}

	// iterate over queue items
	for qi := range items {
		if qi == nil {
			// NOTE: this shouldn't happen, but also is fine to ignore
			l.Warn("nil queue item in backlog item iterator")
			continue
		}

		// Check if it's a run
		if !qi.Data.Identifier.RunID.IsZero() {
			if c.If != nil {
				evt, err := s.loadFirstEventForCancellation(ctx, c, qi.Data.Identifier)
				if err != nil {
					l.Error("error loading state for cancellation", "error", err, "queue_item", qi)
					return fmt.Errorf("error loading state for cancellation: %w", err)
				}

				ok, err := expressions.EvaluateBoolean(ctx, *c.If, map[string]any{"event": evt})
				if err != nil {
					// NOTE: log but don't exit here, since we want to conitnue
					l.Error("error evaluating cancellation expression", "error", err, "queue_item", qi)
					continue
				}

				// this queue item shouldn't be cancelled
				if !ok {
					continue
				}
			}

			if err := s.exec.Cancel(ctx, sv2.IDFromV1(qi.Data.Identifier), execution.CancelRequest{
				CancellationID: &c.ID,
			}); err != nil {
				return err
			}

			continue
		}

		// dequeue the item
		if err := s.queue.Dequeue(ctx, shard.Name(), *qi); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) handleEagerCancelRun(ctx context.Context, c cqrs.Cancellation) error {
	l := s.log.With(
		"kind", c.Kind.String(),
		"cancellation", c,
	)

	runID, err := ulid.Parse(c.TargetID)
	if err != nil {
		l.Error("invalid runID provided for cancellation", "error", err)
		return fmt.Errorf("error parsing runID provided: %w", err)
	}

	id := sv2.ID{
		RunID:      runID,
		FunctionID: c.FunctionID,
		Tenant: sv2.Tenant{
			AccountID: c.AccountID,
			EnvID:     c.WorkspaceID,
			AppID:     c.AppID,
		},
	}

	return s.exec.Cancel(ctx, id, execution.CancelRequest{
		CancellationID: &c.ID,
	})
}

func (s *Service) handleEagerCancelBulkRun(ctx context.Context, c cqrs.Cancellation) error {
	l := s.log.With(
		"kind", c.Kind.String(),
		"cancellation", c,
	)

	var from time.Time
	if c.StartedAfter != nil {
		from = c.StartedAfter.Add(-time.Duration(consts.PriorityFactorMax) * time.Second)
	}
	// Queue scores include priority; filter the original run times below.
	until := c.StartedBefore.Add(-time.Duration(consts.PriorityFactorMin) * time.Second)

	scope := queue.Scope{
		AccountID:  c.AccountID,
		EnvID:      c.WorkspaceID,
		FunctionID: c.FunctionID,
	}
	shard, err := s.shards.Resolve(ctx, scope, c.QueueName)
	if err != nil {
		return fmt.Errorf("error selecting shard for cancellation: %w", err)
	}

	items, err := shard.ItemsByPartition(ctx, queue.Scope{
		AccountID:  c.AccountID,
		EnvID:      c.WorkspaceID,
		FunctionID: c.FunctionID,
	}, c.FunctionID.String(), from, until)
	if errors.Is(err, rueidis.Nil) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("error retrieving partition items: %w", err)
	}

	// Iterate over queue items
	for qi := range items {
		if qi == nil {
			// NOTE: this shouldn't happen but is fine to ignore.
			l.Warn("nil queue item in partition item iterator")
			continue
		}

		if !cancellation.ContainsTime(c, ulid.Time(qi.Data.Identifier.RunID.Time())) {
			continue
		}

		if c.If != nil {
			evt, err := s.loadFirstEventForCancellation(ctx, c, qi.Data.Identifier)
			if err != nil {
				l.Warn("error loading state for cancellation", "error", err, "queue_item", qi)
				continue
			}

			ok, err := expressions.EvaluateBoolean(ctx, *c.If, map[string]any{"event": evt})
			if err != nil {
				// NOTE: log but don't exit here, since we want to conitnue
				l.Error("error evaluating cancellation expression", "error", err, "queue_item", qi)
				continue
			}

			// this queue item shouldn't be cancelled
			if !ok {
				continue
			}
		}

		if err := s.exec.Cancel(ctx, sv2.IDFromV1(qi.Data.Identifier), execution.CancelRequest{
			CancellationID: &c.ID,
		}); err != nil {
			l.Warn("error cancelling run", "error", err, "queue_item", qi)
			continue
		}
	}
	return nil
}

// loadFirstEventForCancellation loads and decodes the triggering event of a run
// so conditional cancellation expressions can evaluate against it.
func (s *Service) loadFirstEventForCancellation(ctx context.Context, c cqrs.Cancellation, v1id state.Identifier) (map[string]any, error) {
	id := sv2.IDFromV1(v1id)
	if id.Tenant.AccountID == uuid.Nil {
		id.Tenant.AccountID = c.AccountID
	}
	if id.FunctionID == uuid.Nil {
		id.FunctionID = c.FunctionID
	}
	events, err := s.state.LoadEvents(ctx, id)
	if err != nil {
		return nil, err
	}
	if len(events) == 0 {
		return nil, state.ErrEventNotFound
	}
	var evt map[string]any
	if err := json.Unmarshal(events[0], &evt); err != nil {
		return nil, fmt.Errorf("error unmarshalling event: %w", err)
	}
	return evt, nil
}

func (s *Service) handleCronHealthCheck(ctx context.Context, item queue.Item) error {
	l := s.log.With("handler", "cron-health-check")

	var ci cron.CronItem
	if err := json.Unmarshal(item.Payload.(json.RawMessage), &ci); err != nil {
		l.Error("error unmarshalling cron item", "item", item)
		return queue.NeverRetryError(fmt.Errorf("error unmarshalling cron item: %w", err))
	}

	if ci.Op != enums.CronHealthCheck {
		return queue.NeverRetryError(fmt.Errorf("rejecting cron-health-check, invalid CronItem.Op: %s", ci.Op))
	}

	hcTime := ci.ID.Timestamp()
	l.Trace("starting cron health check", "scheduled_health_check_time", hcTime)

	cqrsFns, err := s.data.GetFunctions(ctx)
	if err != nil {
		return fmt.Errorf("error accessing scheduled functions: %w", err)
	}

	eg := errgroup.Group{}
	var success int64
	var errored int64
	var failed int64
	eg.SetLimit(20)

	for _, cqrsFn := range cqrsFns {
		fn := inngest.Function{}
		_ = json.Unmarshal([]byte(cqrsFn.Config), &fn)

		accountID := consts.DevServerAccountID
		envID := consts.DevServerEnvID
		appID := cqrsFn.AppID

		for _, cronExpr := range fn.ScheduleExpressions() {
			fn := fn
			accountID := accountID
			envID := envID
			appID := appID
			cronExpr := cronExpr

			eg.Go(func() error {
				l := s.log.With("fnID", fn.ID, "cronExpr", cronExpr, "fnVersion", fn.FunctionVersion)

				status, err := s.croner.HealthCheck(ctx, accountID, envID, fn.ID, cronExpr, fn.FunctionVersion)
				if err != nil {
					atomic.AddInt64(&errored, 1)
					l.Error("health check failed", "err", err)
					return fmt.Errorf("health check failed for fn:%s fnV:%d cron:%s with %w", fn.ID, fn.FunctionVersion, cronExpr, err)
				}

				if !status.Scheduled {
					l.Warn("cron health check failed, re-syncing")
					err = s.croner.Sync(ctx, cron.CronItem{
						ID:              ulid.MustNew(ulid.Now(), rand.Reader),
						AccountID:       accountID,
						WorkspaceID:     envID,
						AppID:           appID,
						FunctionID:      fn.ID,
						FunctionVersion: fn.FunctionVersion,
						Expression:      cronExpr,
						Op:              enums.CronInit,
					})
					if err != nil {
						atomic.AddInt64(&errored, 1)
						l.Error("failed to sync on health check failure", "err", err)
						return fmt.Errorf("health check failed to sync fn %s: %w", fn.ID, err)
					}
					atomic.AddInt64(&failed, 1)
				} else {
					atomic.AddInt64(&success, 1)
				}
				return nil
			})
		}
	}

	err = eg.Wait()
	l.Trace("health checks finished", "success", success, "failed", failed, "errors", errored)

	if err != nil {
		return fmt.Errorf("some cron health checks errored %w", err)
	}

	// enqueue next health check.
	return s.croner.EnqueueNextHealthCheck(ctx)
}

func (s *Service) handleCronSync(ctx context.Context, item queue.Item) error {
	l := s.log.With("handler", "cron-sync")

	var ci cron.CronItem
	if err := json.Unmarshal(item.Payload.(json.RawMessage), &ci); err != nil {
		l.Error("error unmarshalling cron item", "item", item)
		return queue.NeverRetryError(fmt.Errorf("error unmarshalling cron item: %w", err))
	}
	l.Trace("cron sync", "item", ci)

	// handle the schedule update
	if _, err := s.croner.ScheduleNext(ctx, ci); err != nil {
		// TODO does this need special error handling?
		l.Error("Failed to schedule next cron run", "err", err)
		return fmt.Errorf("error upserting cron schedule: %w", err)
	}

	return nil
}

// handleCron schedules the function run for the cron item, and enqueues the next schedule
//
// NOTE
// operations need to be idempotent for this function so it doesn't end up breaking the
// scheduling loop for random reasons
func (s *Service) handleCron(ctx context.Context, item queue.Item) error {
	l := s.log.With("handler", "cron")

	var ci cron.CronItem
	if err := json.Unmarshal(item.Payload.(json.RawMessage), &ci); err != nil {
		l.Error("error unmarshalling cron item", "item", item)
		return queue.NeverRetryError(fmt.Errorf("error unmarshalling cron item: %w", err))
	}

	l = l.With("functionID", ci.FunctionID, "cronExpr", ci.Expression, "fnVersion", ci.FunctionVersion, "scheduleTime", ci.ID.Timestamp())
	l.Trace("handling cron")

	// JIT check to verify function exists and is not archived
	fn, err := s.data.GetFunctionByInternalUUID(ctx, ci.FunctionID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			l.Debug("Breaking cron cycle, function does not exist")
			// function doesn't exist, no action needed
			return nil
		}
		return fmt.Errorf("error retrieving function: %w", err)
	}
	// function is archived/deleted, so don't do anything
	if fn.IsArchived() {
		l.Debug("Breaking cron cycle, function is archived")
		return nil
	}

	// JIT check to verify function version is current
	conf, err := fn.InngestFunction()
	if err != nil {
		return fmt.Errorf("error converting function to config: %w", err)
	}
	if conf.FunctionVersion > ci.FunctionVersion {
		l.Debug("Breaking cron cycle, function version was upgraded")
		return nil
	}

	// ensure that the function has the same cron expression.
	if !conf.HasCronExpression(ci.Expression) {
		l.Debug("Breaking cron cycle, cron trigger no longer exists")
		return nil
	}

	// Compute fireAt from the live function config so jitter changes take effect
	// immediately, rather than waiting for the next cron cycle.
	scheduledAt := ci.ID.Timestamp()
	jitter := conf.CronJitter(ci.Expression)
	fireAt := scheduledAt
	if jitter > 0 {
		jobID := ci.JobID
		if jobID == "" {
			l.Error("CronItem.JobID is empty, using fallback seed for jitter")
			jobID = fmt.Sprintf("%s:%s:%d", ci.FunctionID, ci.Expression, scheduledAt.UnixMilli())
		}
		fireAt = scheduledAt.Add(cron.DeterministicJitter(jobID, inngest.MinCronJitter, jitter))
	}

	l = l.With("jitter", jitter, "fireAt", fireAt)

	idempotencyKey := ci.ID.Timestamp().UTC().Format(time.RFC3339)

	evt := event.NewBaseTrackedEvent(event.Event{
		ID:   idempotencyKey,
		Name: consts.FnCronName,
		Data: map[string]any{
			"cron":        ci.Expression,
			"scheduledAt": scheduledAt.UTC().Format(time.RFC3339),
			"fireAt":      fireAt.UTC().Format(time.RFC3339),
		},
		Timestamp: fireAt.UnixMilli(),
	}, nil)

	// publish cron event to pubsub
	go func(ctx context.Context) {
		byt, err := json.Marshal(evt)
		if err != nil {
			l.Error("error marshalling cron event", "error", err)
			return
		}

		if err = s.publisher.Publish(
			ctx,
			s.config.EventStream.Service.TopicName(),
			pubsub.Message{
				Name:      event.EventReceivedName,
				Data:      string(byt),
				Timestamp: time.Now(),
			},
		); err != nil {
			l.Error("error publishing cron event", "error", err)
		}
	}(ctx)

	ctx, span := run.NewSpan(ctx,
		run.WithNewRoot(),
		run.WithName(consts.OtelSpanCron),
		run.WithScope(consts.OtelScopeCron),
		run.WithSpanAttributes(
			attribute.String(consts.OtelSysFunctionID, conf.ID.String()),
			attribute.Int(consts.OtelSysFunctionVersion, conf.FunctionVersion),
			attribute.String(consts.OtelSysEventIDs, evt.GetEvent().ID),
			attribute.String(consts.OtelSysCronExpr, ci.Expression),
			attribute.Int64(consts.OtelSysCronTimestamp, scheduledAt.UnixMilli()),
			attribute.Int64(consts.OtelSysCronFireAt, fireAt.UnixMilli()),
		),
	)
	defer span.End()

	// NOTE
	// should this also handle batching and rate limit like runner.initialize?
	// seems kinda weird to have those settisngs with cron tbh
	_, _, err = s.Executor().Schedule(ctx, execution.ScheduleRequest{
		AccountID:      ci.AccountID,
		WorkspaceID:    ci.WorkspaceID,
		AppID:          ci.AppID,
		Function:       *conf,
		Events:         []event.TrackedEvent{evt},
		At:             &fireAt,
		IdempotencyKey: &idempotencyKey,
	})

	metrics.IncrExecutorScheduleCount(ctx, metrics.CounterOpt{
		PkgName: pkgName,
		Tags: map[string]any{
			"type":   "cron",
			"status": ScheduleStatus(err),
		},
	})

	if err != nil {
		if !errors.Is(err, queue.ErrQueueItemExists) &&
			!errors.Is(err, state.ErrIdentifierExists) &&
			!errors.Is(err, ErrFunctionSkippedIdempotency) {
			l.ReportError(err, "error scheduling cron function execution")
			s.deleteStateOnFinalRoutingError(ctx, item, err)
			return fmt.Errorf("error scheduling run for cron: %w", err)
		}
		l.Trace("cron function run already scheduled")
	} else {
		l.Trace("cron function run scheduled", "idempotencyKey", idempotencyKey)
	}

	// enqueue the next schedule
	_, err = s.croner.ScheduleNext(ctx, ci)
	return err
}

// handleLoopInput starts one run for a tick, a wake, an inbox, or an expired
// subscription item.  the run's first event is the tick, wake, inbox, or
// expired event, which carries the key, the loop id of the loop record, and
// the wake id or the inbox id, so the executor derives the input from it
// like any other run.  the event is published to the event stream
// the way a cron event is, so the dashboard shows it as the run's trigger.
// an ended instance, a missing function, and a function that is no longer a
// loop all drop the item.  an item whose loop id is not the loop id of the
// record in the store counts as one for an ended instance.  a skipped wake
// or inbox item is dropped.  a tick that is skipped, or that fails on its last attempt,
// runs again one tick interval later.
//
// the event id is random, so a second run of the same item starts a second
// run of the loop.  the queue runs an item twice when a worker stops after
// the schedule and before the dequeue.  the handler then gets the same tick
// or the same wake id twice.
func (s *Service) handleLoopInput(ctx context.Context, item queue.Item) error {
	l := s.log.With("handler", "loop", "item_kind", item.Kind, "fn_id", item.Identifier.WorkflowID)

	payload, ok := item.Payload.(queue.PayloadLoop)
	if !ok {
		return queue.NeverRetryError(fmt.Errorf("unexpected loop item payload: %T", item.Payload))
	}

	fn, err := s.data.GetFunctionByInternalUUID(ctx, item.Identifier.WorkflowID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			l.Warn("dropping loop input, function does not exist")
			return nil
		}
		return fmt.Errorf("error retrieving function for loop input: %w", err)
	}
	if fn.IsArchived() {
		l.Warn("dropping loop input, function is archived")
		return nil
	}
	conf, err := fn.InngestFunction()
	if err != nil {
		return fmt.Errorf("error converting function to config: %w", err)
	}
	if conf.Loop == nil {
		l.Warn("dropping loop input, function is no longer a loop")
		return nil
	}

	var evt event.Event
	switch payload.Kind {
	case loops.InputTick:
		evt = loops.NewTickEvent(payload.Key, payload.LoopID)
	case loops.InputWake:
		evt = loops.NewWakeEvent(payload.Key, payload.ID, payload.LoopID)
	case loops.InputSubscription:
		evt = loops.NewInboxEvent(payload.Key, payload.ID, payload.LoopID)
	case loops.InputExpired:
		evt = loops.NewExpiredEvent(payload.Key, payload.ID, payload.LoopID)
	default:
		return queue.NeverRetryError(fmt.Errorf("unexpected loop input kind %q", payload.Kind))
	}
	evt = loops.WithEventScope(evt, payload.Scope)
	tracked := event.NewBaseTrackedEvent(evt, nil)

	// the app id comes from the function, since an inbox item is enqueued from
	// a pause, which has no app id.
	_, _, err = s.Executor().Schedule(ctx, execution.ScheduleRequest{
		AccountID:   item.Identifier.AccountID,
		WorkspaceID: item.Identifier.WorkspaceID,
		AppID:       fn.AppID,
		Function:    *conf,
		Events:      []event.TrackedEvent{tracked},
	})

	metrics.IncrExecutorScheduleCount(ctx, metrics.CounterOpt{
		PkgName: pkgName,
		Tags: map[string]any{
			"type":   "loop",
			"status": ScheduleStatus(err),
		},
	})

	switch {
	case err == nil:
	case errors.Is(err, ErrLoopEnded):
		l.Debug("dropping loop input, instance ended", "key", payload.Key)
		return nil
	case errors.Is(err, ErrFunctionSkipped):
		if payload.Kind == loops.InputTick && conf.Loop.Tick > 0 {
			return requeueLoopTick(err, conf.Loop.Tick)
		}
		return nil
	default:
		err = fmt.Errorf("error scheduling loop run: %w", err)
		if payload.Kind == loops.InputTick && conf.Loop.Tick > 0 && !queue.ShouldRetry(err, item.Attempt, item.GetMaxAttempts()) {
			return requeueLoopTick(err, conf.Loop.Tick)
		}
		return err
	}

	// publish the event to pubsub, as the cron handler does.  the publish
	// runs after the handler returns and uses a context the queue cannot
	// cancel.  the event is published once the run exists.  a dropped input
	// publishes nothing.
	if s.publisher != nil {
		go func(ctx context.Context) {
			byt, err := json.Marshal(tracked)
			if err != nil {
				l.Error("error marshalling loop event", "error", err)
				return
			}
			if err = s.publisher.Publish(
				ctx,
				s.config.EventStream.Service.TopicName(),
				pubsub.Message{
					Name:      event.EventReceivedName,
					Data:      string(byt),
					Timestamp: time.Now(),
				},
			); err != nil {
				l.Error("error publishing loop event", "error", err)
			}
		}(context.WithoutCancel(ctx))
	}
	return nil
}

// handleLoopExpire hands an expiry item to the executor, which has the loop
// store, the inbox store, and the pause manager that the cleanup uses.
func (s *Service) handleLoopExpire(ctx context.Context, item queue.Item) error {
	e, ok := s.exec.(*executor)
	if !ok {
		return fmt.Errorf("executor %T cannot handle loop expiry items", s.exec)
	}
	return e.handleLoopExpire(ctx, item)
}

// handleLoopSubscriptionExpire removes a subscription at its ttl and then
// starts one run with the expired input kind.  the removal comes first, so a
// subscribe in that run creates a new subscription with a new ttl.  an item
// whose subscription is already gone starts no run.  if the run fails to
// schedule after the removal, the retry of the item finds no subscription
// and starts no run.
func (s *Service) handleLoopSubscriptionExpire(ctx context.Context, item queue.Item) error {
	e, ok := s.exec.(*executor)
	if !ok {
		return fmt.Errorf("executor %T cannot handle loop subscription expiry items", s.exec)
	}
	removed, err := e.expireLoopSubscription(ctx, item)
	if err != nil || !removed {
		return err
	}
	return s.handleLoopInput(ctx, item)
}

// requeueLoopTick returns the error that makes the queue run the same tick
// item again one tick interval from now.  the attempt count of the item does
// not go up.  only a run that finishes enqueues the next tick, so without it
// a tick that started no run is the last tick of the instance until another
// input arrives.
func requeueLoopTick(cause error, tick time.Duration) error {
	at := time.Now().Add(tick)
	return queue.RetryAtError(queue.AlwaysRetryError(cause), &at)
}

func (s *Service) findFunctionByID(ctx context.Context, fnID uuid.UUID) (*inngest.Function, error) {
	fns, err := s.data.Functions(ctx)
	if err != nil {
		return nil, err
	}
	for _, f := range fns {
		if f.ID == fnID {
			return &f, nil
		}
	}
	return nil, fmt.Errorf("no function found with ID: %s", fnID)
}

func (s *Service) handleJobPromote(ctx context.Context, item queue.Item) error {
	l := s.log.With("run_id", item.Identifier.RunID.String())

	data, ok := item.Payload.(queue.PayloadJobPromote)
	if !ok {
		return fmt.Errorf("unable to get data from job promotion: %T", item.Payload)
	}

	l = l.With("job_id", data.PromoteJobID, "scheduled_at", time.UnixMilli(data.ScheduledAt))

	// Retrieve current queue shard for sleep item. The account might have been migrated
	// to a different shard since the original sleep item was enqueued, so we must fetch the shard now.
	shard, err := s.shards.Resolve(ctx, queue.Scope{
		AccountID:  item.Identifier.AccountID,
		FunctionID: item.Identifier.WorkflowID,
		EnvID:      item.Identifier.WorkspaceID,
	}, nil)
	if err != nil {
		return fmt.Errorf("could not retrieve queue shard for job promotion:%w", err)
	}

	// The sleep item should usually exist
	qi, err := shard.LoadQueueItem(ctx, data.PromoteJobID)
	if err != nil {
		if errors.Is(err, queue.ErrQueueItemNotFound) {
			return nil
		}

		return fmt.Errorf("could not load queue item: %w", err)
	}

	// Ignore sleep scavenging if already leased
	if qi.IsLeased(time.Now()) {
		return nil
	}

	// Grab the score, which already handles promotion by fudigng the time to
	// be that of the actual run ID, prioritizing older runs.
	nextTime := time.UnixMilli(qi.Score(time.Now()))
	err = s.queue.Requeue(ctx, shard.Name(), *qi, nextTime)
	if err != nil && !errors.Is(err, queue.ErrQueueItemNotFound) {
		return fmt.Errorf("could not requeue job with promoted time: %w", err)
	}

	l.Trace("promoted queue item")

	return nil
}
