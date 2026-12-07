package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/execution"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/execution/state"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
	"github.com/inngest/inngest/pkg/util"
)

const (
	// finalizeJobAgeAlertThreshold is the live age beyond which a KindFinalize
	// job emits an alert warning and counter. It must stay below
	// SemaphoreIdempotencyTTL so operators can intervene before release
	// idempotency keys expire.
	finalizeJobAgeAlertThreshold = 15 * time.Minute

	// finalizeLostRunReason tags metrics for runs finalized by KindFinalize
	// after all normal jobs ended without an inline terminal Finalize.
	finalizeLostRunReason = "finalize-job-lost-run"
)

// executeFinalizeJob handles queue.KindFinalize jobs enqueued atomically by the
// queue when a tracked run's normal job count reaches zero.
//
// It bypasses normal step execution, StartedAt mutation, and function-run
// validation:
//  1. Load run metadata. If state is gone, Finalize already ran through Delete
//     (and by Section 4.2 every manual semaphore release succeeded), so return
//     nil to ack F. Any other load error is returned for retry.
//  2. If the queue or shard implements queue.QueueRunInspector, check for live
//     normal jobs. Errors fail closed (retry F). If NormalJobs > 0, the
//     Section 4.1 ordering contract was violated: log + increment metric and
//     return nil so F is acked without finalizing (the queue re-arms F when
//     NormalJobs reaches 0 again).
//  3. Finalize the run as failed ("lost" reason), releasing any held manual
//     semaphores before claimFinalization and state deletion. Any error (such
//     as errSemaphoreRelease) is returned so F retries with capped backoff.
func (e *executor) executeFinalizeJob(ctx context.Context, id state.Identifier, item queue.Item) error {
	if id.WorkspaceID == uuid.Nil {
		id.WorkspaceID = item.WorkspaceID
	}
	if e.conditionalTracer != nil {
		var spanCtx context.Context
		spanCtx, span := e.conditionalTracer.NewUserSpan(ctx, "executor.ExecuteFinalize", id.AccountID, id.WorkspaceID, id.WorkflowID)
		ctx = spanCtx
		defer span.End()
	}

	jobID := queue.JobIDFromContext(ctx)
	if item.JobID != nil {
		jobID = *item.JobID
	}

	baseLog := e.log
	if baseLog == nil {
		baseLog = logger.StdlibLogger(ctx)
	}
	l := baseLog.With(
		"account_id", id.AccountID,
		"env_id", id.WorkspaceID,
		"app_id", id.AppID,
		"fn_id", id.WorkflowID,
		"run_id", id.RunID,
		"job_id", jobID,
	)
	ctx = logger.WithStdlib(ctx, l)

	// Alert when F has been live longer than the threshold (Sections 3.5 & 8.2).
	createdAt := item.EnqueuedAt
	if createdAt.IsZero() {
		createdAt = item.At
	}
	if !createdAt.IsZero() {
		if age := e.now().Sub(createdAt); age > finalizeJobAgeAlertThreshold {
			l.Warn(
				"finalize job exceeded age alert threshold",
				"age", age,
				"threshold", finalizeJobAgeAlertThreshold,
				"attempt", item.Attempt,
			)
			metrics.RecordCounterMetric(ctx, 1, metrics.CounterOpt{
				PkgName:     pkgName,
				MetricName:  "finalize_job_age_alert_total",
				Description: "Total number of finalize jobs executed past the age alert threshold",
			})
		}
	}

	stateID := sv2.IDFromV1(id)

	// Step 1: Load metadata. Missing state proves Finalize already released
	// manual semaphores and deleted state (Section 4.2).
	md, err := e.smv2.LoadMetadata(ctx, stateID)
	if isRunStateGone(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("error loading metadata for finalize job: %w", err)
	}

	// Step 2: Guard against premature F if a normal job is still live.
	scope := queue.Scope{
		AccountID:  md.ID.Tenant.AccountID,
		EnvID:      md.ID.Tenant.EnvID,
		FunctionID: md.ID.FunctionID,
	}
	inspector, err := e.resolveRunInspector(ctx, scope, item)
	if err != nil {
		return fmt.Errorf("error resolving queue run inspector for finalize job: %w", err)
	}
	if inspector != nil {
		status, err := inspector.InspectTrackedRun(ctx, scope, md.ID.RunID)
		if err != nil {
			return fmt.Errorf("error inspecting tracked run for finalize job: %w", err)
		}
		if status.NormalJobs > 0 {
			l.Warn(
				"finalize job observed live normal jobs; acking without finalizing",
				"normal_jobs", status.NormalJobs,
				"finalizing", status.Finalizing,
				"tracked", status.Tracked,
			)
			metrics.RecordCounterMetric(ctx, 1, metrics.CounterOpt{
				PkgName:     pkgName,
				MetricName:  "finalize_job_live_jobs_detected_total",
				Description: "Total number of finalize jobs acked without finalizing because normal jobs were still live",
			})
			return nil
		}
	}

	// Step 3: Load events and slug while state is still intact, then Finalize
	// as a lost/failed run.
	retryConf := util.NewRetryConf(util.WithRetryConfRetryableErrors(func(err error) bool {
		return !isRunStateGone(err)
	}))
	evts, err := util.WithRetry(ctx, "state.LoadEvents", func(ctx context.Context) ([]json.RawMessage, error) {
		return e.smv2.LoadEvents(ctx, md.ID)
	}, retryConf)
	if err != nil && !isRunStateGone(err) {
		return fmt.Errorf("error loading events for finalize job: %w", err)
	}
	if err != nil {
		l.Warn("finalizing lost run without events", "error", err)
	}

	fnSlug := md.Config.FunctionSlug()
	if fnSlug == "" && e.fl != nil {
		fn, err := util.WithRetry(ctx, "LoadFunction", func(ctx context.Context) (*state.ExecutorFunction, error) {
			return e.fl.LoadFunction(ctx, md.ID.Tenant.EnvID, md.ID.FunctionID)
		}, util.NewRetryConf())
		if err != nil {
			return fmt.Errorf("error loading function for finalize job: %w", err)
		}
		if fn != nil && fn.Function != nil {
			fnSlug = fn.Function.Slug
		}
	}

	stdErr := state.StandardError{
		Name:    state.InngestErrInternal,
		Message: "The function run was lost because all remaining queue jobs ended without completing the run.",
	}
	stdErr.Error = stdErr.String()
	failed := state.DriverResponse{
		Err:     &stdErr.Name,
		Output:  stdErr.Serialize(execution.StateErrorKey),
		NoRetry: true,
	}

	l.Warn("finalizing lost run from finalize job", "started_at", md.Config.StartedAt)

	if err := e.Finalize(ctx, execution.FinalizeOpts{
		Metadata: md,
		Response: execution.FinalizeResponse{
			Type:           execution.FinalizeResponseDriver,
			DriverResponse: failed,
		},
		Optional: execution.FinalizeOptional{
			FnSlug:      fnSlug,
			InputEvents: evts,
			Reason:      finalizeLostRunReason,
		},
	}); err != nil {
		return fmt.Errorf("error finalizing run in finalize job: %w", err)
	}

	e.RunFunctionFinishedLifecycle(ctx, md, item, evts, failed)
	return nil
}

func (e *executor) resolveRunInspector(ctx context.Context, scope queue.Scope, item queue.Item) (queue.QueueRunInspector, error) {
	if inspector, ok := e.queue.(queue.QueueRunInspector); ok {
		return inspector, nil
	}
	if e.shards == nil {
		return nil, nil
	}

	shardName := queue.ShardIDFromContext(ctx)
	if shardName == "" && item.RunInfo != nil {
		shardName = item.RunInfo.QueueShardName
	}

	var (
		shard queue.QueueShard
		err   error
	)
	if shardName != "" {
		shard, err = e.shards.ByName(shardName)
	} else {
		shard, err = e.shards.Resolve(ctx, scope, nil)
	}
	if err != nil {
		return nil, err
	}
	if inspector, ok := shard.(queue.QueueRunInspector); ok {
		return inspector, nil
	}
	return nil, nil
}
