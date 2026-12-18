package constraintapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/util/errs"
	"github.com/oklog/ulid/v2"
)

// SemaphoreOwner identifies one durable lifecycle instance within an account.
// IDs must never be reused for a different instance of that lifecycle.
type SemaphoreOwner struct {
	Type string
	ID   string
}

const SemaphoreOwnerTypeRun = "run"

func RunSemaphoreOwner(id ulid.ULID) SemaphoreOwner {
	return SemaphoreOwner{Type: SemaphoreOwnerTypeRun, ID: id.String()}
}

var ErrSemaphoreOwnerClosed = errors.New("semaphore owner is closed")
var ErrSemaphoreOwnershipUnsupported = errors.New("capacity manager does not support semaphore ownership")

// SemaphoreOwnerCursor identifies the next page, including the shard for a
// manager that scans more than one store.
type SemaphoreOwnerCursor struct {
	Shard    string
	Position uint64
}

type SemaphoreOwnerPage struct {
	Shard   string
	Next    SemaphoreOwnerCursor
	Records []SemaphoreOwnerRecord
}

type SemaphoreOwnerLister interface {
	ListSemaphoreOwners(context.Context, SemaphoreOwnerCursor) (SemaphoreOwnerPage, error)
}

// OwnedSemaphoreCapacityManager is an optional capacity store capability.
// Callers can choose this capability before issuing a request that needs it.
type OwnedSemaphoreCapacityManager interface {
	CapacityManager
	LeaseConstraintAdder

	// AcquireForOwner atomically grants one item lease and claims the request's
	// manual semaphores for owner. Subsequent acquisitions reuse those claims.
	AcquireForOwner(context.Context, *CapacityAcquireRequest, SemaphoreOwner) (*CapacityAcquireResponse, errs.InternalError)

	// AddLeaseConstraintsForOwner acquires manual semaphores for the owner and adds
	// item semaphores to the existing lease in one operation.
	AddLeaseConstraintsForOwner(context.Context, *CapacityExtendLeaseRequest, []ConstraintItem, SemaphoreOwner) (*CapacityExtendLeaseResponse, []ConstraintItem, errs.InternalError)

	// CloseSemaphoreOwner returns all claims for the owner once, and fences late
	// acquire/extend requests. The caller decides when the owner is terminal.
	CloseSemaphoreOwner(context.Context, uuid.UUID, SemaphoreOwner) error

	// ReconcileSemaphoreOwners visits one page of outstanding owners on this
	// shard. The caller supplies an authoritative terminal-state check.
	ReconcileSemaphoreOwners(context.Context, SemaphoreOwnerCursor, func(context.Context, SemaphoreOwnerRecord) (bool, error)) (SemaphoreOwnerCursor, error)
}

// SemaphoreOwnerRecord provides enough routing information to consult the
// owner's source of truth.
type SemaphoreOwnerRecord struct {
	Owner      SemaphoreOwner `json:"owner"`
	AccountID  uuid.UUID      `json:"account"`
	EnvID      uuid.UUID      `json:"env"`
	FunctionID uuid.UUID      `json:"fn"`
}

const semaphoreOwnerIndex = "{cs}:sem:owners"

var _ OwnedSemaphoreCapacityManager = (*redisCapacityManager)(nil)

func (o SemaphoreOwner) key(accountID uuid.UUID) (string, error) {
	if accountID == uuid.Nil || o.Type == "" || o.ID == "" || len(o.Type) > 64 || len(o.ID) > 256 {
		return "", errors.New("account and a valid semaphore owner are required")
	}
	// Length-prefix the type to avoid aliases between arbitrary owner types and IDs.
	identity := fmt.Sprintf("%d:%s%s", len(o.Type), o.Type, o.ID)
	return fmt.Sprintf("{cs}:%s:sem:owner:%x", accountScope(accountID), sha256.Sum256([]byte(identity))), nil
}

func (r *redisCapacityManager) AcquireForOwner(ctx context.Context, req *CapacityAcquireRequest, owner SemaphoreOwner) (*CapacityAcquireResponse, errs.InternalError) {
	ownerKey, err := owner.key(req.AccountID)
	if err != nil {
		return nil, errs.Wrap(0, false, "%w", err)
	}
	if req.Amount != 1 {
		return nil, errs.Wrap(0, false, "owned semaphore acquisitions require one item")
	}
	seen := map[string]struct{}{}
	for _, ci := range req.Constraints {
		if ci.Kind != ConstraintKindSemaphore || ci.Semaphore == nil {
			continue
		}
		key := ci.Semaphore.UsageKey(req.AccountID)
		if _, dup := seen[key]; dup {
			return nil, errs.Wrap(0, false, "duplicate semaphore bucket")
		}
		seen[key] = struct{}{}
	}
	return r.acquire(ctx, req, ownerKey, &owner)
}

func (r *redisCapacityManager) CloseSemaphoreOwner(ctx context.Context, accountID uuid.UUID, owner SemaphoreOwner) error {
	key, err := owner.key(accountID)
	if err != nil {
		return err
	}
	return scripts["semaphore_owner_close"].Exec(ctx, r.client, []string{key, semaphoreOwnerIndex}, nil).Error()
}

func (r *redisCapacityManager) AddLeaseConstraintsForOwner(ctx context.Context, req *CapacityExtendLeaseRequest, constraints []ConstraintItem, owner SemaphoreOwner) (*CapacityExtendLeaseResponse, []ConstraintItem, errs.InternalError) {
	return r.addLeaseConstraints(ctx, req, constraints, &owner)
}

func (r *redisCapacityManager) ListSemaphoreOwners(ctx context.Context, cursor SemaphoreOwnerCursor) (SemaphoreOwnerPage, error) {
	page, err := r.client.Do(ctx, r.client.B().Hscan().Key(semaphoreOwnerIndex).Cursor(cursor.Position).Count(100).Build()).AsScanEntry()
	if err != nil {
		return SemaphoreOwnerPage{}, err
	}
	result := SemaphoreOwnerPage{Next: SemaphoreOwnerCursor{Position: page.Cursor}}
	for i := 1; i < len(page.Elements); i += 2 {
		var record SemaphoreOwnerRecord
		if err := json.Unmarshal([]byte(page.Elements[i]), &record); err != nil {
			logger.StdlibLogger(ctx).Error("invalid semaphore owner record", "error", err)
			continue
		}
		result.Records = append(result.Records, record)
	}
	return result, nil
}

func (r *redisCapacityManager) ReconcileSemaphoreOwners(ctx context.Context, cursor SemaphoreOwnerCursor, terminal func(context.Context, SemaphoreOwnerRecord) (bool, error)) (SemaphoreOwnerCursor, error) {
	page, err := r.ListSemaphoreOwners(ctx, cursor)
	if err != nil {
		return cursor, err
	}
	err = ReconcileSemaphoreOwnerPage(ctx, page.Records, terminal, r.CloseSemaphoreOwner)
	return page.Next, err
}

// ReconcileSemaphoreOwnerPage keeps the authoritative state check at the caller.
func ReconcileSemaphoreOwnerPage(
	ctx context.Context, records []SemaphoreOwnerRecord,
	terminal func(context.Context, SemaphoreOwnerRecord) (bool, error),
	closeOwner func(context.Context, uuid.UUID, SemaphoreOwner) error,
) error {
	var result error
	for _, record := range records {
		done, err := terminal(ctx, record)
		if err == nil && done {
			err = closeOwner(ctx, record.AccountID, record.Owner)
		}
		result = errors.Join(result, err)
	}
	return result
}

// SemaphoreOwnershipForwarder lets a capacity manager wrapper pass owner
// requests through without mixing them with cached or shadow admissions.
type SemaphoreOwnershipForwarder struct {
	OwnerManager CapacityManager
}

func (f SemaphoreOwnershipForwarder) AcquireForOwner(ctx context.Context, req *CapacityAcquireRequest, owner SemaphoreOwner) (*CapacityAcquireResponse, errs.InternalError) {
	if manager, ok := f.OwnerManager.(OwnedSemaphoreCapacityManager); ok {
		return manager.AcquireForOwner(ctx, req, owner)
	}
	return nil, errs.Wrap(0, false, "%w", ErrSemaphoreOwnershipUnsupported)
}

func (f SemaphoreOwnershipForwarder) AddLeaseConstraintsForOwner(ctx context.Context, req *CapacityExtendLeaseRequest, constraints []ConstraintItem, owner SemaphoreOwner) (*CapacityExtendLeaseResponse, []ConstraintItem, errs.InternalError) {
	if manager, ok := f.OwnerManager.(OwnedSemaphoreCapacityManager); ok {
		return manager.AddLeaseConstraintsForOwner(ctx, req, constraints, owner)
	}
	return nil, nil, errs.Wrap(0, false, "%w", ErrSemaphoreOwnershipUnsupported)
}

func (f SemaphoreOwnershipForwarder) CloseSemaphoreOwner(ctx context.Context, accountID uuid.UUID, owner SemaphoreOwner) error {
	if manager, ok := f.OwnerManager.(OwnedSemaphoreCapacityManager); ok {
		return manager.CloseSemaphoreOwner(ctx, accountID, owner)
	}
	return ErrSemaphoreOwnershipUnsupported
}

func (f SemaphoreOwnershipForwarder) ListSemaphoreOwners(ctx context.Context, cursor SemaphoreOwnerCursor) (SemaphoreOwnerPage, error) {
	if manager, ok := f.OwnerManager.(SemaphoreOwnerLister); ok {
		return manager.ListSemaphoreOwners(ctx, cursor)
	}
	return SemaphoreOwnerPage{}, ErrSemaphoreOwnershipUnsupported
}

func (f SemaphoreOwnershipForwarder) ReconcileSemaphoreOwners(ctx context.Context, cursor SemaphoreOwnerCursor, terminal func(context.Context, SemaphoreOwnerRecord) (bool, error)) (SemaphoreOwnerCursor, error) {
	if manager, ok := f.OwnerManager.(OwnedSemaphoreCapacityManager); ok {
		return manager.ReconcileSemaphoreOwners(ctx, cursor, terminal)
	}
	return cursor, ErrSemaphoreOwnershipUnsupported
}
