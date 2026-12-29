package constraintapi

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/util/errs"
)

// ErrAddLeaseConstraintsUnsupported indicates that the serving backend does
// not implement lease updates. Dispatch must retry rather than acquire a second lease.
var ErrAddLeaseConstraintsUnsupported = errors.New("capacity manager does not support adding lease constraints")

// AddLeaseConstraints forwards the operation through a manager wrapper.
// Deprecated: call manager.AddLeaseConstraints directly.
func AddLeaseConstraints(ctx context.Context, manager CapacityManager, req *CapacityExtendLeaseRequest, constraints []ConstraintItem) (*CapacityExtendLeaseResponse, []ConstraintItem, errs.InternalError) {
	return manager.AddLeaseConstraints(ctx, req, constraints)
}

// ValidateLeaseConstraints validates the additive operation without mutating
// capacity. Other constraint kinds can define their own semantics here later.
func ValidateLeaseConstraints(accountID uuid.UUID, constraints []ConstraintItem) error {
	if len(constraints) == 0 || len(constraints) > MaxConstraints {
		return fmt.Errorf("invalid number of additional constraints")
	}
	seen := map[string]struct{}{}
	for _, ci := range constraints {
		if ci.Kind != ConstraintKindSemaphore || ci.Semaphore == nil {
			return fmt.Errorf("cannot add constraint kind %q to a lease", ci.Kind)
		}
		if ci.Concurrency != nil || ci.Throttle != nil || ci.RateLimit != nil {
			return fmt.Errorf("additional semaphore contains a different constraint kind")
		}
		sem := ci.Semaphore
		if sem.ID == "" || sem.Weight < 1 ||
			(sem.Release != SemaphoreReleaseAuto && sem.Release != SemaphoreReleaseManual) {
			return fmt.Errorf("invalid additional semaphore")
		}
		key := sem.UsageKey(accountID)
		if _, dup := seen[key]; dup {
			return fmt.Errorf("duplicate additional semaphore bucket")
		}
		seen[key] = struct{}{}
	}
	return nil
}

var _ CapacityManager = (*redisCapacityManager)(nil)

func (r *redisCapacityManager) AddLeaseConstraints(ctx context.Context, req *CapacityExtendLeaseRequest, constraints []ConstraintItem) (*CapacityExtendLeaseResponse, []ConstraintItem, errs.InternalError) {
	return r.addLeaseConstraints(ctx, req, constraints, nil)
}

func (r *redisCapacityManager) addLeaseConstraints(ctx context.Context, req *CapacityExtendLeaseRequest, constraints []ConstraintItem, owner *SemaphoreOwner) (*CapacityExtendLeaseResponse, []ConstraintItem, errs.InternalError) {
	var ownerKey string
	if owner != nil {
		var err error
		ownerKey, err = owner.key(req.AccountID)
		if err != nil {
			return nil, nil, errs.Wrap(0, false, "%w", err)
		}
	}
	if err := ValidateLeaseConstraints(req.AccountID, constraints); err != nil {
		return nil, nil, errs.Wrap(0, false, "%w", err)
	}
	additions := make([]SerializedSemaphoreConstraint, len(constraints))
	for i, item := range constraints {
		sem := item.Semaphore
		additions[i] = SerializedSemaphoreConstraint{
			CounterKey: sem.UsageKey(req.AccountID), CapacityKey: sem.CapacityKey(req.AccountID),
			Weight: int(sem.Weight), Release: sem.Release,
		}
	}
	res, err := r.updateLease(ctx, req, additions, ownerKey, owner)
	if err != nil {
		return nil, nil, err
	}
	var exhausted []ConstraintItem
	for _, index := range res.internalDebugState.ExhaustedSemaphores {
		if index < 1 || index > len(constraints) {
			return nil, nil, errs.Wrap(0, false, "invalid exhausted semaphore index")
		}
		exhausted = append(exhausted, constraints[index-1])
	}
	return res, exhausted, nil
}
