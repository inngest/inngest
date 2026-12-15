package constraintapi

import (
	"context"

	"github.com/inngest/inngest/pkg/util/errs"
)

// SemaphoreLeaseExtender can atomically add item semaphores to a live lease.
type SemaphoreLeaseExtender interface {
	// If a semaphore is exhausted, the original lease is untouched. If the
	// lease is gone, the response contains neither a lease ID nor a denial.
	ExtendLeaseWithSemaphores(context.Context, *CapacityExtendLeaseRequest, []SemaphoreConstraint) (*CapacityExtendLeaseResponse, []SemaphoreConstraint, errs.InternalError)
}

var _ SemaphoreLeaseExtender = (*redisCapacityManager)(nil)

func (r *redisCapacityManager) ExtendLeaseWithSemaphores(ctx context.Context, req *CapacityExtendLeaseRequest, semaphores []SemaphoreConstraint) (*CapacityExtendLeaseResponse, []SemaphoreConstraint, errs.InternalError) {
	if len(semaphores) == 0 || len(semaphores) > MaxConstraints {
		return nil, nil, errs.Wrap(0, false, "invalid number of additional semaphores")
	}
	seen := map[string]struct{}{}
	additions := make([]SerializedSemaphoreConstraint, len(semaphores))
	for i, sem := range semaphores {
		if sem.ID == "" || sem.Weight < 1 ||
			(sem.Release != SemaphoreReleaseAuto && sem.Release != SemaphoreReleaseManual) {
			return nil, nil, errs.Wrap(0, false, "invalid additional semaphore")
		}
		key := sem.UsageKey(req.AccountID)
		if _, dup := seen[key]; dup {
			return nil, nil, errs.Wrap(0, false, "duplicate additional semaphore bucket")
		}
		seen[key] = struct{}{}
		additions[i] = SerializedSemaphoreConstraint{
			CounterKey: key, CapacityKey: sem.CapacityKey(req.AccountID),
			Weight: int(sem.Weight), Release: sem.Release,
		}
	}
	res, err := r.extendLease(ctx, req, additions)
	if err != nil {
		return nil, nil, err
	}
	var exhausted []SemaphoreConstraint
	for _, index := range res.internalDebugState.ExhaustedSemaphores {
		if index < 1 || index > len(semaphores) {
			return nil, nil, errs.Wrap(0, false, "invalid exhausted semaphore index")
		}
		exhausted = append(exhausted, semaphores[index-1])
	}
	return res, exhausted, nil
}
