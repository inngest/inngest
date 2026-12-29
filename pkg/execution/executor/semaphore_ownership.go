package executor

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/inngest/inngest/pkg/constraintapi"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/util"
	"github.com/oklog/ulid/v2"
)

func (e *executor) semaphoreOwnerForRun(ctx context.Context, md sv2.Metadata) *constraintapi.SemaphoreOwner {
	if len(constraintapi.ManualReleaseSemaphores(md.Config.Semaphores)) == 0 ||
		e.durableSemaphoreOwnership == nil || !e.durableSemaphoreOwnership(ctx, md.ID.Tenant.AccountID) {
		return nil
	}
	owner := constraintapi.RunSemaphoreOwner(md.ID.RunID)
	return &owner
}

// Claims belong to the run from admission, even if cancellation happens before StartedAt.
func (e *executor) closeRunSemaphoreOwner(ctx context.Context, md sv2.Metadata) error {
	owner := md.Config.SemaphoreOwner
	if owner == nil {
		return nil
	}
	if *owner != constraintapi.RunSemaphoreOwner(md.ID.RunID) {
		return fmt.Errorf("finalize run with semaphore owner that does not match run ID")
	}
	manager, ok := e.capacityManager.(constraintapi.OwnedSemaphoreCapacityManager)
	if !ok {
		return fmt.Errorf("finalize run with owned semaphores: incompatible capacity manager")
	}
	_, err := util.WithRetry(ctx, "close-semaphore-owner", func(ctx context.Context) (struct{}, error) {
		return struct{}{}, manager.CloseSemaphoreOwner(ctx, md.ID.Tenant.AccountID, *owner)
	}, util.NewRetryConf())
	return err
}

// RunSemaphoreOwnerReconciler processes outstanding claims until ctx is cancelled.
func (e *executor) RunSemaphoreOwnerReconciler(ctx context.Context) {
	manager, ok := e.capacityManager.(constraintapi.OwnedSemaphoreCapacityManager)
	if !ok {
		return
	}

	ticker := e.clock.NewTicker(15 * time.Second)
	defer ticker.Stop()
	var cursor constraintapi.SemaphoreOwnerCursor
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.Chan():
			next, err := manager.ReconcileSemaphoreOwners(ctx, cursor, e.isSemaphoreOwnerTerminal)
			if errors.Is(err, constraintapi.ErrSemaphoreOwnershipUnsupported) {
				continue
			}
			if err != nil && ctx.Err() == nil {
				logger.StdlibLogger(ctx).Error("could not reconcile semaphore owners", "error", err)
			}
			cursor = next
		}
	}
}

func (e *executor) isSemaphoreOwnerTerminal(ctx context.Context, record constraintapi.SemaphoreOwnerRecord) (bool, error) {
	if record.Owner.Type != constraintapi.SemaphoreOwnerTypeRun {
		return false, nil
	}
	runID, err := ulid.ParseStrict(record.Owner.ID)
	if err != nil {
		return false, err
	}
	// Start items can acquire a claim only after state creation. Authoritative
	// absence here covers a missed release after finalization deleted that
	// state. A live or sleeping run still has state and retains its claim.
	exists, err := e.smv2.Exists(ctx, sv2.ID{
		RunID: runID, FunctionID: record.FunctionID,
		Tenant: sv2.Tenant{AccountID: record.AccountID, EnvID: record.EnvID},
	})
	return !exists && err == nil, err
}

func sameSemaphoreOwner(a, b *constraintapi.SemaphoreOwner) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
