package executor

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/execution"
	"github.com/inngest/inngest/pkg/execution/apiresult"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/execution/state"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/headers"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/service"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
	"github.com/inngest/inngest/pkg/tracing"
	"github.com/inngest/inngest/pkg/tracing/meta"
	"github.com/inngest/inngest/pkg/util"
	"github.com/oklog/ulid/v2"
)

// cancelationGracePeriod is the amount of time we add when marking a cancelled function as finished.  This
// allows any in-flight steps to complete and report their status, which prevents orphaned steps and ensures
// that the function's final status is correct.
const cancelationGracePeriod = 10 * time.Second

const (
	runStateDeleteStatusSuccess = "success"
	runStateDeleteStatusFailed  = "failed"

	runStateAccountPlanFree       = "free"
	runStateAccountPlanSelfServe  = "self_serve"
	runStateAccountPlanEnterprise = "enterprise"
	runStateAccountPlanUnknown    = "unknown"
)

// Finalize performs run finalization, which involves sending the function
// finished/failed event and deleting state.
func (e *executor) Finalize(ctx context.Context, opts execution.FinalizeOpts) error {
	ctx = context.WithoutCancel(ctx)
	l := logger.StdlibLogger(ctx)

	var endTimeOffset time.Duration
	status := opts.Status()
	if status == enums.StepStatusCancelled {
		endTimeOffset = cancelationGracePeriod
	}

	err := e.tracerProvider.UpdateSpan(ctx, &tracing.UpdateSpanOptions{
		EndTime:       e.now(),
		EndTimeOffset: endTimeOffset,
		Debug:         &tracing.SpanDebugData{Location: "executor.finalize"},
		Metadata:      &opts.Metadata,
		TargetSpan:    tracing.RunSpanRefFromMetadata(&opts.Metadata),
		Status:        opts.Status(),
		Attributes:    finalizeSpanAttributes(opts),
	})
	if err != nil {
		// TODO This should be a warning/error once these spans are critical.
		l.Debug(
			"error updating run span end time",
			"error", err,
			"run_id", opts.Metadata.ID.RunID,
			"target_span", tracing.RunSpanRefFromMetadata(&opts.Metadata),
		)
	}

	// If there are no input events, fetch them.
	if len(opts.Optional.InputEvents) == 0 {
		opts.Optional.InputEvents, err = e.smv2.LoadEvents(ctx, opts.Metadata.ID)
		if err != nil {
			l.Warn(
				"error loading run events to finalize",
				"error", err,
				"run_id", opts.Metadata.ID.RunID,
			)
		}
	}

	// an object run that finishes as failed or cancelled still ticks, so the
	// instance does not stall.  the key comes from the run's events, which
	// are gone once the state is deleted below.
	e.finalizeFailedObjectRun(ctx, opts.Metadata, status, opts.Optional.InputEvents)

	if err := e.closeRunSemaphoreOwner(ctx, opts.Metadata); err != nil {
		// After state deletion the owner reconciler can retry the close.
		l.ReportError(err, "could not close run semaphore owner")
	}

	// release the function concurrency slot of a run that has StartedAt in
	// run metadata.  a run that was cancelled while queued has no StartedAt
	// and no slot.  this runs before state deletion because StartedAt is in
	// run metadata, and the run ID is the idempotency key of the release.
	if opts.Metadata.Config.SemaphoreOwner == nil && e.semaphoreManager == nil && len(constraintapi.ManualReleaseSemaphores(opts.Metadata.Config.Semaphores)) > 0 {
		l.Error(
			"semaphore manager is nil but run holds semaphores, leading to deadlock",
			"run_id", opts.Metadata.ID.RunID,
			"semaphores", len(opts.Metadata.Config.Semaphores),
		)
	}

	if e.semaphoreManager != nil {
		for _, sem := range e.semaphoresToRelease(ctx, opts.Metadata) {
			// Retry semaphore release — a failure here means the semaphore is permanently
			// held, which deadlocks all future runs waiting on capacity.
			_, releaseErr := util.WithRetry(ctx, "release-semaphore", func(ctx context.Context) (struct{}, error) {
				return struct{}{}, e.semaphoreManager.ReleaseSemaphore(
					ctx,
					opts.Metadata.ID.Tenant.AccountID,
					sem.ID,
					sem.EvaluatedKeyHash,
					opts.Metadata.ID.RunID.String(),
					sem.Weight,
				)
			}, util.NewRetryConf())
			if releaseErr != nil {
				l.Error(
					"error releasing semaphore on finalize after retries",
					"error", releaseErr,
					"run_id", opts.Metadata.ID.RunID,
					"semaphore", sem.ID,
				)
			}
		}
	}

	// Load defers BEFORE Delete since they live in state and won't survive the
	// deletion. Retry on transient failures so the events get a chance to
	// publish even when Redis is briefly unavailable. Defer-related failures
	// are best-effort: log and continue with no defer events rather than
	// blocking Finalize. The downstream cleanup (Delete, finalizeRemoveJobs,
	// finalizeEvents for function.X) must still run regardless.
	loadDefersStart := e.now()
	defers, deferErr := util.WithRetry(ctx, "state.LoadDefers",
		func(ctx context.Context) (map[string]sv2.Defer, error) {
			return e.smv2.LoadDefers(ctx, opts.Metadata.ID)
		},
		util.NewRetryConf(),
	)
	metrics.HistogramDefersLoadDuration(ctx, e.now().Sub(loadDefersStart), metrics.HistogramOpt{
		PkgName: pkgName,
	})
	if deferErr != nil {
		l.Error(
			"error loading defers to finalize; continuing without defer events",
			"error", deferErr,
			"run_id", opts.Metadata.ID.RunID,
		)
	}
	metrics.HistogramDefersPerRun(ctx, int64(len(defers)), metrics.HistogramOpt{
		PkgName: pkgName,
	})

	// Build defer events from the loaded map BEFORE Delete (resolves fnSlug
	// using the in-memory function loader, not state). The actual publish
	// happens in finalizeEvents so all finalize-time events go through a
	// single finishHandler call.
	deferEvents, err := e.buildDeferEvents(ctx, opts, defers)
	if err != nil {
		l.Error(
			"error building deferred schedule events; continuing without defer events",
			"error", err,
			"run_id", opts.Metadata.ID.RunID,
		)
	}

	finalizationClaim := e.claimFinalization(ctx, opts.Metadata)

	// Delete the function state in every case.
	err = e.smv2.Delete(ctx, opts.Metadata.ID)
	deleteStatus := runStateDeleteStatusSuccess
	if err != nil {
		deleteStatus = runStateDeleteStatusFailed
		l.Error(
			"error deleting state in finalize",
			"error", err,
			"run_id", opts.Metadata.ID.RunID,
		)
	}

	metricTags := e.finalizeMetricTags(ctx, status, opts)

	metrics.HistogramRunStateResidenceDuration(ctx, e.now().Sub(opts.Metadata.ID.RunID.Timestamp()), metrics.HistogramOpt{
		PkgName: pkgName,
		Tags:    finalizeDeleteMetricTags(metricTags, deleteStatus),
	})

	metrics.HistogramRunStateStepCount(ctx, int64(opts.Metadata.Metrics.StepCount), metrics.HistogramOpt{
		PkgName: pkgName,
		Tags:    metricTags,
	})

	metrics.IncrRunFinalizedCounter(ctx, metrics.CounterOpt{
		PkgName: pkgName,
		Tags:    metricTags,
	})

	e.finalizeRemoveJobs(ctx, opts)

	// finalizeEvents creates function finished events, and also attempts to fast-resume
	// any parent function that invoked this run. Defer events are published as
	// part of the same finishHandler call.
	if !finalizationClaim.Claimed() {
		return nil
	}
	if err := e.finalizeEvents(ctx, opts, deferEvents); err != nil {
		if releaseErr := finalizationClaim.Release(ctx); releaseErr != nil {
			logger.StdlibLogger(ctx).Warn(
				"error releasing finalization claim after failed publish",
				"error", releaseErr,
				"run_id", opts.Metadata.ID.RunID,
			)
			return errors.Join(err, releaseErr)
		}
		return err
	}
	return nil
}

// FinalizePermanentlyFailedRun fails the run of a job that the queue is about
// to permanently fail.  If the executor didn't already finalize the run there's
// nothing left in the queue to drive it, so it would otherwise stay Running
// forever (eg. a system error on the last attempt of a fn w/ retries: 0).
//
// This returns an error if the run's state or function couldn't be loaded, in
// which case the caller must keep the job queued instead of dropping it.  We never finalize w/o
// the run's events if they still exist, as Finalize deletes state and builds the
// function finished/failed events (and so failure handlers and invoke results)
// from them.
func (e *executor) FinalizePermanentlyFailedRun(ctx context.Context, item queue.Item, resp *state.DriverResponse, jobErr error) error {
	if resp != nil && resp.Final() {
		// The executor already finalized the run w/ this response.
		return nil
	}
	if errors.Is(jobErr, state.ErrFunctionCancelled) {
		return nil
	}
	// NOTE: We don't skip based on jobErr being eg. ErrEventNotFound, as the
	// run's metadata may still exist.  Loading the metadata below decides
	// whether the run's state is actually gone.

	l := logger.StdlibLogger(ctx)
	id := sv2.IDFromV1(item.Identifier)
	retryConf := util.NewRetryConf(util.WithRetryConfRetryableErrors(func(err error) bool {
		return !isRunStateGone(err)
	}))

	md, err := util.WithRetry(ctx, "state.LoadMetadata", func(ctx context.Context) (sv2.Metadata, error) {
		return e.smv2.LoadMetadata(ctx, id)
	}, retryConf)
	if isRunStateGone(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("error loading metadata to finalize permanently failed run: %w", err)
	}

	// Load events before finalizing as Finalize deletes state.
	evts, err := util.WithRetry(ctx, "state.LoadEvents", func(ctx context.Context) ([]json.RawMessage, error) {
		return e.smv2.LoadEvents(ctx, id)
	}, retryConf)
	if err != nil && !isRunStateGone(err) {
		return fmt.Errorf("error loading events to finalize permanently failed run: %w", err)
	}
	if err != nil {
		// The metadata exists but the events are gone, so finalizing w/o them is
		// the best we can do (as Cancel does).
		l.Warn("finalizing permanently failed run w/o events", "error", err, "run_id", id.RunID)
	}

	// Resolve the slug while the run's state still exists.  Finalize otherwise
	// loads the function after deleting state, and if that fails no function
	// failed event is sent and the job can't be retried.  Runs store the slug
	// at schedule time, so the loader is only a fallback for older runs.
	fnSlug := md.Config.FunctionSlug()
	if fnSlug == "" {
		fn, err := util.WithRetry(ctx, "LoadFunction", func(ctx context.Context) (*state.ExecutorFunction, error) {
			return e.fl.LoadFunction(ctx, md.ID.Tenant.EnvID, md.ID.FunctionID)
		}, util.NewRetryConf())
		if err != nil {
			return fmt.Errorf("error loading function to finalize permanently failed run: %w", err)
		}
		fnSlug = fn.Function.Slug
	}

	stdErr := state.StandardError{
		Name:    state.InngestErrInternal,
		Message: "The function run failed due to an internal error and could not continue.",
	}
	stdErr.Error = stdErr.String()
	failed := state.DriverResponse{
		Err:     &stdErr.Name,
		Output:  stdErr.Serialize(execution.StateErrorKey),
		NoRetry: true,
	}

	l.Warn("finalizing permanently failed run", "error", jobErr, "run_id", id.RunID)

	if err := e.Finalize(ctx, execution.FinalizeOpts{
		Metadata: md,
		Response: execution.FinalizeResponse{
			Type:           execution.FinalizeResponseDriver,
			DriverResponse: failed,
		},
		Optional: execution.FinalizeOptional{
			FnSlug:      fnSlug,
			InputEvents: evts,
			Reason:      "permanent-job-failure",
		},
	}); err != nil {
		// State is deleted by this point so retrying the job can't help.
		l.ReportError(err, "error finalizing permanently failed run")
	}

	e.RunFunctionFinishedLifecycle(ctx, md, item, evts, failed)
	return nil
}

// isRunStateGone returns whether err means the run's state no longer exists.
func isRunStateGone(err error) bool {
	return errors.Is(err, state.ErrRunNotFound) ||
		errors.Is(err, state.ErrEventNotFound) ||
		errors.Is(err, sv2.ErrMetadataNotFound)
}

func (e *executor) finalizeMetricTags(ctx context.Context, status enums.StepStatus, opts execution.FinalizeOpts) map[string]any {
	return map[string]any{
		"account_plan": e.accountPlanMetricTag(ctx, opts),
		"reason":       opts.Optional.Reason,
		"status":       status.String(),
	}
}

func finalizeDeleteMetricTags(base map[string]any, deleteStatus string) map[string]any {
	tags := make(map[string]any, len(base)+1)
	for key, val := range base {
		tags[key] = val
	}
	tags["delete_status"] = deleteStatus
	return tags
}

func (e *executor) accountPlanMetricTag(ctx context.Context, opts execution.FinalizeOpts) string {
	if e.accountPlanMetricTagResolver == nil {
		return runStateAccountPlanUnknown
	}
	return normalizeAccountPlanMetricTag(e.accountPlanMetricTagResolver(ctx, opts.Metadata.ID.Tenant.AccountID))
}

func normalizeAccountPlanMetricTag(plan string) string {
	switch strings.TrimSpace(plan) {
	case runStateAccountPlanFree:
		return runStateAccountPlanFree
	case runStateAccountPlanSelfServe:
		return runStateAccountPlanSelfServe
	case runStateAccountPlanEnterprise:
		return runStateAccountPlanEnterprise
	default:
		return runStateAccountPlanUnknown
	}
}

func (e *executor) claimFinalization(ctx context.Context, md sv2.Metadata) sv2.FinalizationClaim {
	if e.finishHandler == nil {
		return sv2.NewFinalizationClaim(false, nil)
	}

	claim, _, err := sv2.TryClaimFinalization(ctx, e.smv2, md)
	if err != nil {
		logger.StdlibLogger(ctx).Warn(
			"error claiming finalization; continuing without dedupe",
			"error", err,
			"run_id", md.ID.RunID,
		)
		return sv2.NewFinalizationClaim(true, nil)
	}

	if !claim.Claimed() {
		logger.StdlibLogger(ctx).Debug(
			"skipping duplicate finalize effects",
			"run_id", md.ID.RunID,
		)
	}

	return claim
}

// buildDeferEvents constructs the inngest/deferred.schedule events for every
// AfterRun defer in `defers`. It does no publishing — the events are returned
// for the caller (Finalize) to fold into the single finishHandler call inside
// finalizeEvents.
//
// Per-defer validation failures (Validate, status filter, malformed Input)
// log and skip the bad record. They are not fatal to the batch.
func (e *executor) buildDeferEvents(
	ctx context.Context,
	opts execution.FinalizeOpts,
	defers map[string]sv2.Defer,
) ([]event.Event, error) {
	if len(defers) == 0 {
		return nil, nil
	}

	fnSlug := opts.Optional.FnSlug
	if fnSlug == "" {
		fnSlug = opts.Metadata.Config.FunctionSlug()
	}
	if fnSlug == "" {
		return nil, fmt.Errorf("function slug missing from run metadata for deferred events")
	}

	now := e.now()
	var events []event.Event

	l := logger.StdlibLogger(ctx).With(
		"run_id", util.SanitizeLogField(opts.Metadata.ID.RunID.String()),
	)

	for _, d := range defers {
		l := l.With(
			"fn_slug", util.SanitizeLogField(d.FnSlug),
			"hashed_id", d.HashedID,
		)

		if err := d.Validate(); err != nil {
			l.Error(
				"invalid defer",
				"error", err,
			)
			metrics.IncrDefersFinalizedCounter(ctx, "invalid", metrics.CounterOpt{PkgName: pkgName})
			continue
		}

		// TODO: what about an immediate execution mode?
		if d.ScheduleStatus != enums.DeferStatusAfterRun {
			metrics.IncrDefersFinalizedCounter(ctx, d.ScheduleStatus.String(), metrics.CounterOpt{PkgName: pkgName})
			continue
		}

		eventID, err := event.DeferEventID(opts.Metadata.ID.RunID, d.HashedID)
		if err != nil {
			l.Error(
				"failed to create defer event ID",
				"error", err,
			)
			metrics.IncrDefersFinalizedCounter(ctx, "invalid", metrics.CounterOpt{PkgName: pkgName})
			continue
		}

		data := map[string]any{}
		if len(d.Input) > 0 {
			if err := json.Unmarshal(d.Input, &data); err != nil {
				l.Error(
					"deferred input is not a JSON object",
					"error", err,
				)
				metrics.IncrDefersFinalizedCounter(ctx, "invalid", metrics.CounterOpt{PkgName: pkgName})
				continue
			}
			if data == nil {
				// Reachable if the input is `null`. We need to set it to an
				// empty map to avoid panicking later
				data = make(map[string]any)
			}
		}

		deferredMeta := event.DeferredScheduleMetadata{
			FnSlug:          d.FnSlug,
			ParentAppID:     opts.Metadata.ID.Tenant.AppID,
			ParentDeferSpan: tracing.DeferSpanRef(opts.Metadata.ID.RunID, d.HashedID),
			ParentFnID:      opts.Metadata.ID.FunctionID,
			ParentFnSlug:    fnSlug,
			ParentRunID:     opts.Metadata.ID.RunID,
		}
		if err := deferredMeta.Validate(); err != nil {
			l.Error(
				"invalid deferred event metadata",
				"error", err,
			)
			metrics.IncrDefersFinalizedCounter(ctx, "invalid", metrics.CounterOpt{PkgName: pkgName})
			continue
		}
		data[consts.InngestEventDataPrefix] = deferredMeta

		// Resolve the defer's session layers onto the deferred event.
		var evtMeta event.EventMeta
		if len(d.Meta) > 0 {
			if err := json.Unmarshal(d.Meta, &evtMeta); err != nil {
				l.Error(
					"deferred meta is not valid JSON",
					"error", err,
				)
				metrics.IncrDefersFinalizedCounter(ctx, "invalid", metrics.CounterOpt{PkgName: pkgName})
				continue
			}
		}
		sessionsMetrics := evtMeta.ResolveSessions()
		metrics.IncrEventSessionsResolvedCounter(
			ctx,
			"defer",
			sessionsMetrics.Manual,
			sessionsMetrics.Propagated,
			sessionsMetrics.Nulling,
			metrics.CounterOpt{PkgName: pkgName},
		)

		// Validate the sessions after the merge.
		//
		// Failure to validate will drop the event, rather than truncate sessions or
		// fail the parent run.
		//
		// Failures are unexpected as we also validate sessions SDK side.
		if err := evtMeta.Sessions.Validate(); err != nil {
			l.Error(
				"deferred sessions failed validation after merge",
				"error", err,
			)
			metrics.IncrDefersFinalizedCounter(ctx, "invalid", metrics.CounterOpt{PkgName: pkgName})
			continue
		}

		events = append(events, event.Event{
			ID:        eventID.String(),
			Name:      consts.FnDeferScheduleName,
			Timestamp: now.UnixMilli(),
			Data:      data,
			Meta:      evtMeta,
		})
		metrics.IncrDefersFinalizedCounter(ctx, "after_run", metrics.CounterOpt{PkgName: pkgName})
	}

	return events, nil
}

// finalizeRemoveJobs removes any other jobs for a finalized run, as the function is
// marked as finished and no other jobs need to execute.
func (e *executor) finalizeRemoveJobs(ctx context.Context, opts execution.FinalizeOpts) {
	l := logger.StdlibLogger(ctx)

	shard, err := e.shards.Resolve(ctx, queue.Scope{
		AccountID:  opts.Metadata.ID.Tenant.AccountID,
		EnvID:      opts.Metadata.ID.Tenant.EnvID,
		FunctionID: opts.Metadata.ID.FunctionID,
	}, nil)
	if err != nil {
		return
	}

	// A concurrent executor may still be enqueuing items for this run (e.g.,
	// a KindSleep item being scheduled while the run is being cancelled). Use
	// a bounded loop: keep sweeping while items are found, up to a maximum
	// number of attempts, to avoid orphaning items enqueued during a sweep.
	const maxSweeps = 3
	for i := 0; i < maxSweeps; i++ {
		removed := e.doRemoveRunJobs(ctx, l, shard, opts)
		if removed == 0 {
			break
		}
		if i < maxSweeps-1 {
			time.Sleep(50 * time.Millisecond)
		}
	}
}

// doRemoveRunJobs performs a single pass of removing all queue items for the given run.
// Returns the number of items successfully dequeued.
func (e *executor) doRemoveRunJobs(ctx context.Context, l logger.Logger, shard queue.QueueShard, opts execution.FinalizeOpts) int {
	// We may be cancelling an in-progress run.  If that's the case, we want to delete any
	// outstanding jobs from the queue, if possible.
	//
	// XXX: Remove this typecast and normalize queue interface to a single package
	// Find all items for the current function run.
	jobs, err := e.queue.RunJobs(
		ctx,
		shard.Name(),
		queue.Scope{
			AccountID:  opts.Metadata.ID.Tenant.AccountID,
			EnvID:      opts.Metadata.ID.Tenant.EnvID,
			FunctionID: opts.Metadata.ID.FunctionID,
		},
		opts.Metadata.ID.RunID,
		1000,
		0,
	)
	if err != nil {
		l.Error(
			"error fetching run jobs",
			"error", err,
			"run_id", opts.Metadata.ID.RunID,
		)
		return 0
	}

	removed := 0
	for _, j := range jobs {
		qi, _ := j.Raw.(*queue.QueueItem)
		if qi == nil {
			continue
		}

		jobID := queue.JobIDFromContext(ctx)
		if jobID != "" && qi.ID == jobID {
			// Do not dequeue the current job that we're working on.
			continue
		}

		err := e.queue.Dequeue(ctx, shard.Name(), *qi)
		if err != nil && !errors.Is(err, queue.ErrQueueItemNotFound) {
			l.Error(
				"error dequeueing run job",
				"error", err,
				"run_id", opts.Metadata.ID.RunID.String(),
			)
		}
		if err == nil {
			removed++
			e.releaseRemovedJobCapacity(l, opts, qi)
		}
	}
	return removed
}

// releaseRemovedJobCapacity gives back the capacity lease of a queue item
// that was removed before a worker picked it up.
//
// With key queues, backlog refill reserves capacity for an item when it moves
// into the ready queue.  The queue releases that lease when it finishes
// processing the item.  An item removed here is never processed, so without
// this release the reservation counts against the function's limits until it
// expires.
//
// An item a worker has leased is skipped: the queue owns its capacity lease
// and releases it when processing ends.  The release is best-effort, as the
// lease still expires if it fails.
func (e *executor) releaseRemovedJobCapacity(l logger.Logger, opts execution.FinalizeOpts, qi *queue.QueueItem) {
	if e.capacityManager == nil || qi.CapacityLease == nil || qi.IsLeased(e.now()) {
		return
	}

	lease := *qi.CapacityLease
	accountID := opts.Metadata.ID.Tenant.AccountID
	service.Go(func() {
		_, err := e.capacityManager.Release(context.Background(), &constraintapi.CapacityReleaseRequest{
			AccountID:      accountID,
			IdempotencyKey: lease.LeaseID.String(),
			LeaseID:        lease.LeaseID,
			LeaseIssuedAt:  time.UnixMilli(lease.IssuedAtMS),
			Source: constraintapi.LeaseSource{
				Service:           constraintapi.ServiceExecutor,
				Location:          constraintapi.CallerLocationItemLease,
				RunProcessingMode: constraintapi.RunProcessingModeBackground,
			},
		})
		if err != nil {
			l.ReportError(err, "failed to release capacity of removed run job", logger.WithErrorReportTags(map[string]string{
				"account_id":  accountID.String(),
				"lease_id":    lease.LeaseID.String(),
				"function_id": opts.Metadata.ID.FunctionID.String(),
			}))
		}
	})
}

func (e *executor) finalizeEvents(ctx context.Context, opts execution.FinalizeOpts, extraEvents []event.Event) error {
	if e.finishHandler == nil {
		// the finishHandler handles sending finalization events.
		return nil
	}

	var (
		// Track whether this run was an invoke.
		isInvoke bool
		fnSlug   = opts.Optional.FnSlug
		evts     = opts.Optional.InputEvents
	)

	// Find the function slug.
	if fnSlug == "" {
		fn, err := e.fl.LoadFunction(ctx, opts.Metadata.ID.Tenant.EnvID, opts.Metadata.ID.FunctionID)
		if err != nil {
			return err
		}
		fnSlug = fn.Function.Slug
	}

	// Parse events for the fail handler before deleting state.
	inputEvents := make([]event.Event, len(evts))
	for n, e := range evts {
		evt, err := event.NewEvent(e)
		if err != nil {
			return err
		}
		inputEvents[n] = *evt
	}

	// Prepare events that we must send
	now := e.now()
	base := &functionFinishedData{
		FunctionID: fnSlug,
		RunID:      opts.Metadata.ID.RunID,
		Events:     inputEvents,
	}
	base.setResponse(opts.Response)

	// We'll send many events - some for each items in the batch.  This ensures that invoke works
	// for batched functions.
	freshEvents := []event.Event{}
	for n, runEvt := range inputEvents {
		if runEvt.Name == event.FnFailedName || runEvt.Name == event.FnFinishedName || runEvt.Name == event.FnCancelledName {
			// Don't recursively trigger internal finish handlers. A cancelled
			// function.cancelled handler must not emit another function.cancelled,
			// or bulk cancellations loop through every subscribed function.
			continue
		}

		invokeID := correlationID(runEvt)
		if invokeID == nil && n > 0 {
			// We only send function finish events for either the first event in a batch or for
			// all events with a correlation ID.
			continue
		}

		isInvoke = true

		// Copy the base data to set the event.
		copied := *base
		copied.Event = runEvt.Map()
		copied.InvokeCorrelationID = invokeID
		data := copied.Map()

		// Add a status field.
		data[consts.InngestEventDataPrefix] = map[string]any{
			"status": opts.Status(),
		}

		// Add an `inngest/function.finished` event.  Lifecycle events carry
		// the sessions of the event they report on, so that runs triggered by
		// them (eg. onFailure handlers) stay in the same sessions.
		freshEvents = append(freshEvents, event.Event{
			ID:        ulid.MustNew(uint64(now.UnixMilli()), rand.Reader).String(),
			Name:      event.FnFinishedName,
			Timestamp: now.UnixMilli(),
			Data:      data,
			Meta:      runEvt.Meta,
		})

		switch opts.Status() {
		case enums.StepStatusCancelled:
			freshEvents = append(freshEvents, event.Event{
				ID:        opts.Metadata.ID.RunID.String(), // using the RunID as the ID prevents duped runs for parallel steps
				Name:      event.FnCancelledName,
				Timestamp: now.UnixMilli(),
				Data:      data,
				Meta:      runEvt.Meta,
			})
		case enums.StepStatusFailed:
			// Legacy - send inngest/function.failed, except for when the function has been cancelled.
			freshEvents = append(freshEvents, event.Event{
				ID:        opts.Metadata.ID.RunID.String(), // using the RunID as the ID prevents duped runs for parallel steps
				Name:      event.FnFailedName,
				Timestamp: now.UnixMilli(),
				Data:      data,
				Meta:      runEvt.Meta,
			})
		}
	}

	// For each event, if this has a correlation ID attempt to resume
	// the invoke parent within a goroutine.
	//
	// Note that sending the event will trigger the event handler pub/sub
	// listener which _also_ attempts to do this;  however, this introduces
	// some small delay due to message stream latency.
	if isInvoke {
		for _, evt := range freshEvents {
			tracked := event.BaseTrackedEvent{
				ID:          ulid.MustParse(evt.ID),
				Event:       evt,
				AccountID:   opts.Metadata.ID.Tenant.AccountID,
				WorkspaceID: opts.Metadata.ID.Tenant.EnvID,
			}
			service.Go(func() {
				err := e.HandleInvokeFinish(context.WithoutCancel(ctx), tracked)
				if err != nil && !errors.Is(err, ErrNoCorrelationID) {
					logger.From(ctx).Error("error fast resuming invoke", "error", err)
				}
			})
		}
	}

	// Append extra events (e.g. inngest/deferred.schedule) AFTER the invoke
	// goroutine loop so they aren't dispatched to HandleInvokeFinish.
	freshEvents = append(freshEvents, extraEvents...)

	return e.finishHandler(ctx, opts.Metadata.ID, freshEvents)
}

func finalizeSpanAttributes(f execution.FinalizeOpts) *meta.SerializableAttrs {
	// We're explicitly not setting any output span reference here and passing
	// `nil` instead. We do this because we need to be setting the function
	// output twice - once for the execution itself and once for the run span -
	// in order to appropriately filter this in Cloud and other data stores.

	switch f.Response.Type {
	case execution.FinalizeResponseAPI:
		return apiAttributes(f.Response.APIResponse)
	case execution.FinalizeResponseRunComplete:
		return runCompleteAttrs(f.Response.RunComplete)
	case execution.FinalizeResponseDriver:
		return tracing.DriverResponseAttrs(&f.Response.DriverResponse, nil)
	}

	panic("unknown finalize response type")
}

func apiAttributes(res apiresult.APIResult) *meta.SerializableAttrs {
	h := http.Header{}
	for k, v := range res.Headers {
		h.Set(k, v)
	}

	compactHeaders := headers.Compact(headers.Redact(h))

	rawAttrs := meta.NewAttrSet()
	meta.AddAttr(rawAttrs, meta.Attrs.IsFunctionOutput, new(true))
	meta.AddAttr(rawAttrs, meta.Attrs.ResponseHeaders, &compactHeaders)
	meta.AddAttr(rawAttrs, meta.Attrs.ResponseStatusCode, &res.StatusCode)
	meta.AddAttr(rawAttrs, meta.Attrs.ResponseOutputSize, new(len(res.Body)))
	// XXX: We always wrap trace output with {"data":T} or {"error":T} for consistency with steps.
	meta.AddAttr(rawAttrs, meta.Attrs.StepOutput, new(util.DataWrap([]byte(res.Body))))

	return rawAttrs
}

func runCompleteAttrs(gen state.GeneratorOpcode) *meta.SerializableAttrs {
	rawAttrs := meta.NewAttrSet()

	meta.AddAttr(rawAttrs, meta.Attrs.IsFunctionOutput, new(true))
	meta.AddAttr(rawAttrs, meta.Attrs.ResponseStatusCode, new(200)) // Must be to have this code.  It's an async fn.
	meta.AddAttr(rawAttrs, meta.Attrs.ResponseOutputSize, new(len(gen.Data)))
	// XXX: We always wrap trace output with {"data":T} or {"error":T} for consistency with steps.
	meta.AddAttr(rawAttrs, meta.Attrs.StepOutput, new(util.DataWrap(gen.Data)))

	rawAttrs = rawAttrs.Merge(tracing.GeneratorAttrs(&gen))

	return rawAttrs
}
