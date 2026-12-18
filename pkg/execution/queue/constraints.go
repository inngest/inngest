package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/service"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
	"github.com/inngest/inngest/pkg/util/errs"
	"github.com/oklog/ulid/v2"
	"go.opentelemetry.io/otel/attribute"
)

const capacityLeaseRenewalGracePeriod = 2 * time.Second

type PartitionConstraintConfig struct {
	FunctionVersion int `json:"fv,omitempty,omitzero"`

	Concurrency PartitionConcurrency `json:"c,omitempty,omitzero"`

	// Throttle configuration, optionally specifying key. If no key is set, the throttle value will be the function ID.
	Throttle *PartitionThrottle `json:"t,omitempty,omitzero"`
}

type CustomConcurrencyLimit struct {
	Mode                enums.ConcurrencyMode  `json:"m"`
	Scope               enums.ConcurrencyScope `json:"s"`
	HashedKeyExpression string                 `json:"k"`
	Limit               int                    `json:"l"`
}

type PartitionThrottle struct {
	// ThrottleKeyExpressionHash is the hashed throttle key expression, if set.
	ThrottleKeyExpressionHash string `json:"tkh,omitempty"`

	// Limit is the actual rate limit
	Limit int `json:"l"`
	// Burst is the busrsable capacity of the rate limit
	Burst int `json:"b"`
	// Period is the rate limit period, in seconds
	Period int `json:"p"`
}

type PartitionConcurrency struct {
	// SystemConcurrency represents the concurrency limit to apply to system queues. Unset on regular function partitions.
	SystemConcurrency int `json:"sc,omitempty"`

	// AccountConcurrency represents the global account concurrency limit. This is unset on system queues.
	AccountConcurrency int `json:"ac,omitempty"`

	// FunctionConcurrency represents the function concurrency limit.
	FunctionConcurrency int `json:"fc,omitempty"`

	// AccountRunConcurrency represents the global account run concurrency limit (how many active runs per account). This is unset on system queues.
	AccountRunConcurrency int `json:"arc,omitempty"`

	// FunctionRunConcurrency represents the function run concurrency limit (how many active runs allowed per function).
	FunctionRunConcurrency int `json:"frc,omitempty"`

	// Up to two custom concurrency keys on user-defined scopes, optionally specifying a key. The key is required
	// on env or account level scopes.
	CustomConcurrencyKeys []CustomConcurrencyLimit `json:"cck,omitempty"`
}

type BacklogRefillConstraintCheckResult struct {
	ItemsToRefill      []string
	ItemCapacityLeases []CapacityLease
	LimitingConstraint enums.QueueConstraint

	RetryAfter time.Time
}

// enqueuedAtTime returns the wall-clock enqueue time for a queue item, or the
// zero value when the item predates the EnqueuedAt schema field. Returning
// zero is important: the constraint cache treats a zero RequestTime as
// unanchored and falls back to its default behavior, so legacy items behave
// the same as before.
func enqueuedAtTime(item *QueueItem) time.Time {
	if item == nil || item.EnqueuedAt == 0 {
		return time.Time{}
	}
	return time.UnixMilli(item.EnqueuedAt)
}

// earliestEnqueuedAt returns the oldest EnqueuedAt across the items, used as
// RequestTime on batched Acquire calls. Items already waiting in the queue
// when the constraint cache populated an "exhausted" entry must bypass that
// stale entry once capacity is freed; the cache compares cache addedAt
// against RequestTime and only bypasses when RequestTime is older.
func earliestEnqueuedAt(items []*QueueItem) time.Time {
	var earliest time.Time
	for _, item := range items {
		t := enqueuedAtTime(item)
		if t.IsZero() {
			continue
		}
		if earliest.IsZero() || t.Before(earliest) {
			earliest = t
		}
	}
	return earliest
}

func ConvertLimitingConstraint(
	constraints PartitionConstraintConfig,
	limitingConstraints []constraintapi.ConstraintItem,
) enums.QueueConstraint {
	constraint := enums.QueueConstraintNotLimited

	for _, c := range limitingConstraints {
		switch {
		// Account concurrency
		case
			c.Kind == constraintapi.ConstraintKindConcurrency &&
				c.Concurrency.Scope == enums.ConcurrencyScopeAccount &&
				c.Concurrency.KeyExpressionHash == "":
			constraint = enums.QueueConstraintAccountConcurrency

		// Function concurrency
		case
			c.Kind == constraintapi.ConstraintKindConcurrency &&
				c.Concurrency.Scope == enums.ConcurrencyScopeFn &&
				c.Concurrency.KeyExpressionHash == "":
			constraint = enums.QueueConstraintFunctionConcurrency

		// Custom concurrency key 1
		case
			len(constraints.Concurrency.CustomConcurrencyKeys) > 0 &&
				c.Kind == constraintapi.ConstraintKindConcurrency &&
				c.Concurrency.Mode == constraints.Concurrency.CustomConcurrencyKeys[0].Mode &&
				c.Concurrency.Scope == constraints.Concurrency.CustomConcurrencyKeys[0].Scope &&
				c.Concurrency.KeyExpressionHash == constraints.Concurrency.CustomConcurrencyKeys[0].HashedKeyExpression:
			constraint = enums.QueueConstraintCustomConcurrencyKey1

		// Custom concurrency key 2
		case
			len(constraints.Concurrency.CustomConcurrencyKeys) > 1 &&
				c.Kind == constraintapi.ConstraintKindConcurrency &&
				c.Concurrency.Mode == constraints.Concurrency.CustomConcurrencyKeys[1].Mode &&
				c.Concurrency.Scope == constraints.Concurrency.CustomConcurrencyKeys[1].Scope &&
				c.Concurrency.KeyExpressionHash == constraints.Concurrency.CustomConcurrencyKeys[1].HashedKeyExpression:
			constraint = enums.QueueConstraintCustomConcurrencyKey2

		// Throttle
		case
			c.Kind == constraintapi.ConstraintKindThrottle:
			constraint = enums.QueueConstraintThrottle

		// Semaphore
		case
			c.Kind == constraintapi.ConstraintKindSemaphore:
			constraint = enums.QueueConstraintSemaphore
		}
	}

	return constraint
}

type ItemLeaseConstraintCheckResult struct {
	// capacityLease optionally returns a capacity lease ID which
	// must be passed to the processing function to be extended
	// while processing the item.
	CapacityLease *CapacityLease

	// ArchivedWorkspaceAppSemaphoreBypassed marks this lease as cleanup-only.
	ArchivedWorkspaceAppSemaphoreBypassed bool

	// limitingConstraint returns the most limiting constraint in case
	// no capacity was available.
	LimitingConstraint enums.QueueConstraint

	RetryAfter time.Time

	// ExhaustedSemaphores lists the semaphores that had no capacity when no
	// lease was granted.  empty when a lease was granted.
	ExhaustedSemaphores []constraintapi.SemaphoreConstraint
}

func ConstraintConfigFromConstraints(
	constraints PartitionConstraintConfig,
) constraintapi.ConstraintConfig {
	config := constraintapi.ConstraintConfig{
		FunctionVersion: constraints.FunctionVersion,
		Concurrency: constraintapi.ConcurrencyConfig{
			AccountConcurrency:     constraints.Concurrency.AccountConcurrency,
			FunctionConcurrency:    constraints.Concurrency.FunctionConcurrency,
			AccountRunConcurrency:  constraints.Concurrency.AccountRunConcurrency,
			FunctionRunConcurrency: constraints.Concurrency.FunctionRunConcurrency,
		},
	}

	if len(constraints.Concurrency.CustomConcurrencyKeys) > 0 {
		config.Concurrency.CustomConcurrencyKeys = make([]constraintapi.CustomConcurrencyLimit, len(constraints.Concurrency.CustomConcurrencyKeys))

		for i, ccl := range constraints.Concurrency.CustomConcurrencyKeys {
			config.Concurrency.CustomConcurrencyKeys[i] = constraintapi.CustomConcurrencyLimit{
				Mode:              ccl.Mode,
				Scope:             ccl.Scope,
				Limit:             ccl.Limit,
				KeyExpressionHash: ccl.HashedKeyExpression,
			}
		}
	}

	if constraints.Throttle != nil {
		config.Throttle = append(config.Throttle, constraintapi.ThrottleConfig{
			Limit:             constraints.Throttle.Limit,
			Burst:             constraints.Throttle.Burst,
			Period:            constraints.Throttle.Period,
			KeyExpressionHash: constraints.Throttle.ThrottleKeyExpressionHash,
		})
	}

	return config
}

func (q *queueProcessor) BacklogRefillConstraintCheck(
	ctx context.Context,
	shadowPart *QueueShadowPartition,
	backlog *QueueBacklog,
	constraints PartitionConstraintConfig,
	items []*QueueItem,
	operationIdempotencyKey string,
	now time.Time,
	keyQueuesEnabled bool,
) (*BacklogRefillConstraintCheckResult, error) {
	itemIDs := make([]string, len(items))
	for i, item := range items {
		itemIDs[i] = item.ID
	}

	if !keyQueuesEnabled {
		return &BacklogRefillConstraintCheckResult{
			ItemsToRefill: itemIDs,
		}, nil
	}

	if q.CapacityManager == nil {
		metrics.IncrBacklogRefillConstraintCheckCounter(ctx, enums.BacklogRefillConstraintCheckReasonConstraintAPIUninitialized.String(), metrics.CounterOpt{
			PkgName: pkgName,
		})
		return &BacklogRefillConstraintCheckResult{
			ItemsToRefill: itemIDs,
		}, nil
	}

	if shadowPart.AccountID == nil || shadowPart.EnvID == nil || shadowPart.FunctionID == nil {
		metrics.IncrBacklogRefillConstraintCheckCounter(ctx, enums.BacklogRefillConstraintCheckReasonIDNil.String(), metrics.CounterOpt{
			PkgName: pkgName,
		})
		return &BacklogRefillConstraintCheckResult{
			ItemsToRefill: itemIDs,
		}, nil
	}

	if !q.AcquireCapacityLeaseOnBacklogRefill {
		metrics.IncrBacklogRefillConstraintCheckCounter(ctx, enums.BacklogRefillConstraintCheckReasonAcquireOnRefillDisabled.String(), metrics.CounterOpt{
			PkgName: pkgName,
		})
		return &BacklogRefillConstraintCheckResult{
			ItemsToRefill: itemIDs,
		}, nil
	}

	// Build constraint items and config.
	// NOTE: Semaphores are NOT included in the batch Acquire... they come directly
	// from queue items.
	constraintsToCheck := constraintItemsFromBacklog(backlog, constraints)
	if len(constraintsToCheck) == 0 {
		return &BacklogRefillConstraintCheckResult{
			ItemsToRefill: itemIDs,
		}, nil
	}

	itemRunIDs := make(map[string]ulid.ULID, len(items))
	leaseIdempotencyKeys := make([]string, len(items))
	itemIDsByLeaseKey := make(map[string]string, len(items))
	for i, item := range items {
		leaseKey := itemConstraintIdempotencyKey(item)
		leaseIdempotencyKeys[i] = leaseKey
		itemIDsByLeaseKey[leaseKey] = item.ID
		itemRunIDs[leaseKey] = item.Data.Identifier.RunID
	}

	var appID uuid.UUID
	if len(items) > 0 {
		appID = items[0].Data.Identifier.AppID
	}

	res, err := q.CapacityManager.Acquire(ctx, &constraintapi.CapacityAcquireRequest{
		AccountID: *shadowPart.AccountID,
		EnvID:     *shadowPart.EnvID,
		// TODO: Make appID available to backlog
		AppID:          appID,
		IdempotencyKey: operationIdempotencyKey,
		FunctionID:     *shadowPart.FunctionID,
		CurrentTime:    now,
		// NOTE: We cannot skip caching for older queue items as this will massively increase load on the Constraint API, leading to latency spikes
		// RequestTime:          earliestEnqueuedAt(items),
		Duration:             QueueLeaseDuration,
		Constraints:          constraintsToCheck,
		Configuration:        ConstraintConfigFromConstraints(constraints),
		Amount:               len(items),
		LeaseIdempotencyKeys: leaseIdempotencyKeys,
		LeaseRunIDs:          itemRunIDs,
		MaximumLifetime:      consts.MaxFunctionTimeout + 30*time.Minute,
		Source: constraintapi.LeaseSource{
			Service:           constraintapi.ServiceExecutor,
			Location:          constraintapi.CallerLocationBacklogRefill,
			RunProcessingMode: constraintapi.RunProcessingModeBackground,
		},
	})
	if err != nil {
		if errors.Is(err, constraintapi.ErrAccountNotFound) {
			metrics.IncrBacklogRefillConstraintCheckCounter(ctx, enums.BacklogRefillConstraintCheckReasonAccountMissing.String(), metrics.CounterOpt{
				PkgName: pkgName,
			})
			return &BacklogRefillConstraintCheckResult{
				ItemsToRefill: nil,
			}, nil
		}

		logger.StdlibLogger(ctx).Error("acquiring capacity lease failed", "err", err, "method", "backlogRefillConstraintCheck", "functionID", *shadowPart.FunctionID)
		metrics.IncrBacklogRefillConstraintCheckCounter(ctx, enums.BacklogRefillConstraintCheckReasonConstraintAPIError.String(), metrics.CounterOpt{
			PkgName: pkgName,
		})
		return nil, fmt.Errorf("could not enforce constraints and acquire lease: %w", err)
	}

	constraint := enums.QueueConstraintNotLimited
	if len(res.ExhaustedConstraints) > 0 {
		constraint = ConvertLimitingConstraint(constraints, res.ExhaustedConstraints)
	}

	if len(res.Leases) == 0 {
		return &BacklogRefillConstraintCheckResult{
			ItemsToRefill:      nil,
			LimitingConstraint: constraint,
			RetryAfter:         res.RetryAfter,
		}, nil
	}

	itemsToRefill := make([]string, 0, len(res.Leases))
	itemCapacityLeases := make([]CapacityLease, 0, len(res.Leases))
	for _, l := range res.Leases {
		// The capacity key includes the attempt, but the queue still uses the original item ID.
		itemID, ok := itemIDsByLeaseKey[l.IdempotencyKey]
		if !ok {
			// Keep usable grants and release any lease we cannot attach to an item.
			log := logger.StdlibLogger(ctx)
			log.Error("unknown item key in backlog capacity lease", "lease_id", l.LeaseID, "function_id", *shadowPart.FunctionID)
			_, err := q.CapacityManager.Release(ctx, &constraintapi.CapacityReleaseRequest{
				AccountID:      *shadowPart.AccountID,
				IdempotencyKey: l.LeaseID.String(),
				LeaseID:        l.LeaseID,
				LeaseIssuedAt:  now,
				Source: constraintapi.LeaseSource{
					Service:           constraintapi.ServiceExecutor,
					Location:          constraintapi.CallerLocationBacklogRefill,
					RunProcessingMode: constraintapi.RunProcessingModeBackground,
				},
			})
			if err != nil {
				log.ReportError(err, "failed to release unmapped backlog capacity lease")
			}
			continue
		}
		itemsToRefill = append(itemsToRefill, itemID)
		itemCapacityLeases = append(itemCapacityLeases, CapacityLease{
			LeaseID:    l.LeaseID,
			IssuedAtMS: now.UnixMilli(),
		})
	}

	return &BacklogRefillConstraintCheckResult{
		ItemsToRefill:      itemsToRefill,
		ItemCapacityLeases: itemCapacityLeases,
		LimitingConstraint: constraint,
	}, nil
}

func semaphoreConstraintItem(sem constraintapi.Semaphore) constraintapi.ConstraintItem {
	return constraintapi.ConstraintItem{
		Kind: constraintapi.ConstraintKindSemaphore,
		Semaphore: &constraintapi.SemaphoreConstraint{
			ID:               sem.ID,
			EvaluatedKeyHash: sem.EvaluatedKeyHash,
			Weight:           sem.Weight,
			Release:          sem.Release,
		},
	}
}

// itemConstraintIdempotencyKey keeps repeated acquisitions within one execution
// attempt idempotent, while a new attempt must consume throttle capacity again.
// Refill and item leasing must share this key to avoid charging twice at dispatch.
func itemConstraintIdempotencyKey(item *QueueItem) string {
	if item.Data.Attempt == 0 {
		// Preserve markers already issued for first attempts during a rolling upgrade.
		return item.ID
	}
	return fmt.Sprintf("%s:attempt:%d", item.ID, item.Data.Attempt)
}

// itemLeaseConstraintCheck determines whether the given queue item
// can start processing with or without checking and updating constraint state.
//
// If enrolled to the Constraint API, constraint checks will be moved to the new API.
// In case of failing API requests and enabled fallback, we will attempt to check
// constraints in the queue during regular Lease operations (while handling idempotency
// in case the Constraint API call succeeded internally).
//
// In the case of using the Constraint API, the item may also receive a capacity lease to be
// extended for the duration of processing.
func (q *queueProcessor) ItemLeaseConstraintCheck(
	ctx context.Context,
	shadowPart *QueueShadowPartition,
	backlog *QueueBacklog,
	constraints PartitionConstraintConfig,
	item *QueueItem,
	now time.Time,
) (ItemLeaseConstraintCheckResult, error) {
	l := logger.StdlibLogger(ctx)

	ownedManager, supportsOwnership := q.CapacityManager.(constraintapi.OwnedSemaphoreCapacityManager)
	owner := item.Data.SemaphoreOwner
	if owner != nil {
		if !supportsOwnership || item.Data.Identifier.RunID == ulid.Zero || item.Data.Kind != KindStart ||
			*owner != constraintapi.RunSemaphoreOwner(item.Data.Identifier.RunID) || !hasManualSemaphore(item.Data.Semaphores) ||
			shadowPart.SystemQueueName != nil || shadowPart.AccountID == nil || shadowPart.EnvID == nil || shadowPart.FunctionID == nil {
			return ItemLeaseConstraintCheckResult{}, fmt.Errorf("cannot admit start item with a semaphore owner")
		}
	}

	// Disable lease checks for system queues
	// NOTE: This also disables constraint updates during processing, for consistency.
	if shadowPart.SystemQueueName != nil {
		return ItemLeaseConstraintCheckResult{}, nil
	}

	if shadowPart.AccountID == nil ||
		shadowPart.EnvID == nil ||
		shadowPart.FunctionID == nil {
		metrics.IncrQueueItemConstraintCheckCounter(ctx, enums.QueueItemConstraintReasonIdNil.String(), metrics.CounterOpt{
			PkgName: pkgName,
		})
		return ItemLeaseConstraintCheckResult{}, nil
	}

	if q.CapacityManager == nil {
		metrics.IncrQueueItemConstraintCheckCounter(ctx, enums.QueueItemConstraintReasonConstraintAPIUninitialized.String(), metrics.CounterOpt{
			PkgName: pkgName,
		})
		return ItemLeaseConstraintCheckResult{}, nil
	}

	ctx, span := q.Options().ConditionalTracer.NewUserSpan(ctx, "queue.ItemLeaseConstraintCheck", *shadowPart.AccountID, *shadowPart.EnvID, *shadowPart.FunctionID)
	defer span.End()

	idempotencyKey := itemConstraintIdempotencyKey(item)

	var (
		// a container for constraints that we'll check
		constraintItems []constraintapi.ConstraintItem
		config          = constraintapi.ConstraintConfig{
			FunctionVersion: constraints.FunctionVersion,
		}
	)

	// Archived Connect apps have no worker capacity, so their app semaphore can
	// otherwise prevent queue items from ever reaching the executor's archived
	// workspace check and being dequeued. This bypass is deliberately limited to
	// the app semaphore; every other constraint remains enforced.
	bypassAppSemaphore := q.bypassArchivedWorkspaceAppSemaphore(
		ctx,
		*shadowPart.AccountID,
		*shadowPart.EnvID,
		item.Data.Semaphores,
	)
	if bypassAppSemaphore {
		span.SetAttributes(attribute.Bool("archived_workspace_app_semaphore_bypass", true))
		metrics.IncrQueueArchivedWorkspaceAppSemaphoreBypassCounter(ctx, metrics.CounterOpt{
			PkgName: pkgName,
			Tags: map[string]any{
				"queue_shard": q.Shard().Name(),
			},
		})
	}
	result := ItemLeaseConstraintCheckResult{
		ArchivedWorkspaceAppSemaphoreBypassed: bypassAppSemaphore,
	}

	needsSemaphores := len(item.Data.Semaphores) > 0 &&
		!q.semaphoreConstraintChecksDisabled(ctx, *shadowPart.AccountID) &&
		(!bypassAppSemaphore || hasNonAppSemaphore(item.Data.Semaphores))

	needsSemaphores = needsSemaphores || owner != nil
	activeRefillLease := item.CapacityLease != nil && item.CapacityLease.LeaseID.Timestamp().After(now)
	adder, supportsExtension := q.CapacityManager.(constraintapi.LeaseConstraintAdder)
	enrichRefillLease := supportsExtension && needsSemaphores

	// A refilled item can wait in the ready queue long enough that its capacity
	// lease no longer covers the first renewal interval. Refresh a still-active
	// lease before dispatch so it cannot expire while the step is running but
	// before ProcessItem's first renewal tick.
	if activeRefillLease && !enrichRefillLease && !q.hasReusableCapacityLease(item, now) {
		if err := q.renewRefillLease(ctx, *shadowPart.AccountID, item); err != nil {
			return ItemLeaseConstraintCheckResult{}, err
		}
	}

	// An expired refill ID can still replay a successful dispatch update.
	switch q.hasReusableCapacityLease(item, now) || (enrichRefillLease && item.CapacityLease != nil) {
	case true:
		// in this case, key queues claimed a bunch of constraints up front and we already have some
		// capacity claimed.
		//
		// run some metrics.
		ttl := item.CapacityLease.LeaseID.Timestamp().Sub(now)
		metrics.HistogramConstraintAPIQueueItemLeaseTTL(ctx, ttl, metrics.HistogramOpt{
			PkgName: pkgName,
			Tags: map[string]any{
				"kq": item.RefilledAt != 0,
			},
		})

		if !needsSemaphores {
			// The refill lease already covers all required capacity.
			span.SetAttributes(attribute.Bool("valid_lease", true))
			result.CapacityLease = item.CapacityLease
			return result, nil
		}

		if enrichRefillLease {
			var additions []constraintapi.ConstraintItem
			for _, sem := range item.Data.Semaphores {
				if bypassAppSemaphore && sem.Kind() == constraintapi.SemaphoreKindApp {
					continue
				}
				additions = append(additions, semaphoreConstraintItem(sem))
			}
			current := item.CapacityLease
			extendReq := &constraintapi.CapacityExtendLeaseRequest{
				AccountID:      *shadowPart.AccountID,
				LeaseID:        current.LeaseID,
				IdempotencyKey: current.LeaseID.String(),
				Duration:       QueueLeaseDuration,
				LeaseIssuedAt:  time.UnixMilli(current.IssuedAtMS),
				Source: constraintapi.LeaseSource{
					Location:          constraintapi.CallerLocationItemLease,
					Service:           constraintapi.ServiceExecutor,
					RunProcessingMode: constraintapi.RunProcessingModeBackground,
				},
			}
			var res *constraintapi.CapacityExtendLeaseResponse
			var exhausted []constraintapi.ConstraintItem
			var err errs.InternalError
			if owner != nil {
				res, exhausted, err = ownedManager.AddLeaseConstraintsForOwner(ctx, extendReq, additions, *owner)
			} else {
				res, exhausted, err = adder.AddLeaseConstraints(ctx, extendReq, additions)
			}
			switch {
			case owner == nil && errors.Is(err, constraintapi.ErrAddLeaseConstraintsUnsupported):
				// A mixed-version deployment can still use the dispatch path
				// for backends that do not support atomic extension.
				switch {
				case !activeRefillLease:
					item.CapacityLease = nil
					constraintItems = constraintItemsFromBacklog(backlog, constraints)
					config = ConstraintConfigFromConstraints(constraints)
				case !q.hasReusableCapacityLease(item, now):
					if err := q.renewRefillLease(ctx, *shadowPart.AccountID, item); err != nil {
						return ItemLeaseConstraintCheckResult{}, err
					}
				}
			case err != nil:
				return ItemLeaseConstraintCheckResult{}, fmt.Errorf("could not add semaphores to capacity lease: %w", err)
			case len(exhausted) > 0:
				result.LimitingConstraint = enums.QueueConstraintSemaphore
				result.ExhaustedSemaphores = exhaustedSemaphores(exhausted)
				return result, nil
			case res.LeaseID != nil && res.LeaseID.Timestamp().After(q.Clock().Now()):
				lease, err := q.prepareUpdatedCapacityLease(ctx, *shadowPart.AccountID, *res.LeaseID, current.IssuedAtMS)
				if err != nil {
					return ItemLeaseConstraintCheckResult{}, err
				}
				result.CapacityLease = lease
				return result, nil
			default:
				// The lease disappeared before dispatch. Claim all applicable
				// constraints with a single fresh acquire.
				item.CapacityLease = nil
				constraintItems = constraintItemsFromBacklog(backlog, constraints)
				config = ConstraintConfigFromConstraints(constraints)
			}
		}
	case false:
		// release expired/near-expiring lease in the background so that capacity
		// is freed promptly.  this is safe to call even if the lease scavenger has
		// already released this lease... the release Lua script checks whether the
		// lease details still exist as an idempotency key, so both ops do not
		// conflict.  see release.lua L48-54.
		if item.CapacityLease != nil {
			expiredLease := item.CapacityLease
			service.Go(func() {
				_, err := q.CapacityManager.Release(context.Background(), &constraintapi.CapacityReleaseRequest{
					AccountID:      *shadowPart.AccountID,
					IdempotencyKey: expiredLease.LeaseID.String(),
					LeaseID:        expiredLease.LeaseID,
					Source: constraintapi.LeaseSource{
						Location:          constraintapi.CallerLocationItemLease,
						Service:           constraintapi.ServiceExecutor,
						RunProcessingMode: constraintapi.RunProcessingModeBackground,
					},
					LeaseIssuedAt: time.UnixMilli(expiredLease.IssuedAtMS),
				})
				if err != nil {
					l.ReportError(err, "failed to release expired capacity", logger.WithErrorReportTags(map[string]string{
						"account_id":  shadowPart.AccountID.String(),
						"lease_id":    expiredLease.LeaseID.String(),
						"function_id": shadowPart.FunctionID.String(),
					}))
				}
			})
		}

		// claim everything from the constraint api: concurrency, keys, throttles, etc.
		constraintItems = constraintItemsFromBacklog(backlog, constraints)
		config = ConstraintConfigFromConstraints(constraints)
	}

	// always add semaphores to each check, as this must be done per queue item.
	for _, sem := range item.Data.Semaphores {
		if bypassAppSemaphore && sem.Kind() == constraintapi.SemaphoreKindApp {
			continue
		}
		constraintItems = append(constraintItems, semaphoreConstraintItem(sem))
		config.Semaphores = append(config.Semaphores, sem)
	}

	if len(constraintItems) == 0 {
		return result, nil
	}

	req := &constraintapi.CapacityAcquireRequest{
		AccountID:            *shadowPart.AccountID,
		EnvID:                *shadowPart.EnvID,
		AppID:                item.Data.Identifier.AppID,
		IdempotencyKey:       idempotencyKey,
		LeaseIdempotencyKeys: []string{idempotencyKey},
		LeaseRunIDs: map[string]ulid.ULID{
			idempotencyKey: item.Data.Identifier.RunID,
		},
		FunctionID:  *shadowPart.FunctionID,
		CurrentTime: now,
		// NOTE: We cannot skip caching for older queue items as this will massively increase load on the Constraint API, leading to latency spikes
		// RequestTime:     enqueuedAtTime(item),
		Duration:        QueueLeaseDuration,
		Constraints:     constraintItems,
		Configuration:   config,
		Amount:          1,
		MaximumLifetime: consts.MaxFunctionTimeout + 30*time.Minute,
		Source: constraintapi.LeaseSource{
			Service:           constraintapi.ServiceExecutor,
			Location:          constraintapi.CallerLocationItemLease,
			RunProcessingMode: constraintapi.RunProcessingModeBackground,
		},
	}
	var res *constraintapi.CapacityAcquireResponse
	var err errs.InternalError
	if owner != nil {
		res, err = ownedManager.AcquireForOwner(ctx, req, *owner)
	} else {
		res, err = q.CapacityManager.Acquire(ctx, req)
	}
	if err != nil {
		if errors.Is(err, constraintapi.ErrAccountNotFound) && owner == nil {
			metrics.IncrQueueItemConstraintCheckCounter(ctx, enums.QueueItemConstraintReasonAccountMissing.String(), metrics.CounterOpt{
				PkgName: pkgName,
			})
			return result, nil
		}

		span.RecordError(err)
		l.Error("acquiring capacity lease failed", "err", err, "method", "itemLeaseConstraintCheck", "constraints", constraints, "item", item, "function_id", *shadowPart.FunctionID)
		metrics.IncrQueueItemConstraintCheckCounter(ctx, enums.QueueItemConstraintReasonConstraintAPIError.String(), metrics.CounterOpt{
			PkgName: pkgName,
		})
		return ItemLeaseConstraintCheckResult{}, fmt.Errorf("could not enforce constraints and acquire lease: %w", err)
	}

	// Attach entire response
	if span.IsRecording() {
		resJSON, _ := json.Marshal(res)
		span.SetAttributes(attribute.String("acquire_response", string(resJSON)))
	}

	constraint := enums.QueueConstraintNotLimited
	if len(res.ExhaustedConstraints) > 0 {
		constraint = ConvertLimitingConstraint(constraints, res.ExhaustedConstraints)
	}

	span.SetAttributes(attribute.String("limiting_constraint", constraint.String()))

	if len(res.Leases) == 0 {
		span.SetAttributes(attribute.Bool("constrained", true))

		result.LimitingConstraint = constraint
		result.RetryAfter = res.RetryAfter
		result.ExhaustedSemaphores = exhaustedSemaphores(res.ExhaustedConstraints)
		return result, nil
	}

	capacityLeaseID := res.Leases[0].LeaseID

	span.SetAttributes(attribute.String("capacity_lease_id", capacityLeaseID.String()))

	result.CapacityLease = &CapacityLease{
		LeaseID:    capacityLeaseID,
		IssuedAtMS: now.UnixMilli(),
	}
	return result, nil
}

func (q *queueProcessor) prepareUpdatedCapacityLease(ctx context.Context, accountID uuid.UUID, leaseID ulid.ULID, issuedAtMS int64) (*CapacityLease, error) {
	item := &QueueItem{CapacityLease: &CapacityLease{LeaseID: leaseID, IssuedAtMS: issuedAtMS}}
	if !q.hasReusableCapacityLease(item, q.Clock().Now()) {
		if err := q.renewRefillLease(ctx, accountID, item); err != nil {
			return nil, err
		}
		if !q.hasReusableCapacityLease(item, q.Clock().Now()) {
			return nil, fmt.Errorf("refreshed capacity lease expires before first renewal")
		}
	}
	return item.CapacityLease, nil
}

func (q *queueProcessor) renewRefillLease(ctx context.Context, accountID uuid.UUID, item *QueueItem) error {
	currentLease := item.CapacityLease
	res, err := q.CapacityManager.ExtendLease(ctx, &constraintapi.CapacityExtendLeaseRequest{
		AccountID: accountID, IdempotencyKey: currentLease.LeaseID.String(), LeaseID: currentLease.LeaseID,
		Duration: QueueLeaseDuration, LeaseIssuedAt: time.UnixMilli(currentLease.IssuedAtMS),
		Source: constraintapi.LeaseSource{
			Location: constraintapi.CallerLocationItemLease, Service: constraintapi.ServiceExecutor,
			RunProcessingMode: constraintapi.RunProcessingModeBackground,
		},
	})
	if err != nil {
		return fmt.Errorf("could not refresh capacity lease before processing: %w", err)
	}
	if res.LeaseID == nil {
		return fmt.Errorf("could not refresh capacity lease before processing: lease expired")
	}
	item.CapacityLease = &CapacityLease{LeaseID: *res.LeaseID, IssuedAtMS: currentLease.IssuedAtMS}
	return nil
}

// exhaustedSemaphores returns the semaphore constraints in the given exhausted
// constraint list.
func exhaustedSemaphores(exhausted []constraintapi.ConstraintItem) []constraintapi.SemaphoreConstraint {
	var sems []constraintapi.SemaphoreConstraint
	for _, ci := range exhausted {
		if ci.Kind != constraintapi.ConstraintKindSemaphore || ci.Semaphore == nil {
			continue
		}
		sems = append(sems, *ci.Semaphore)
	}
	return sems
}

// hasAppSemaphore reports whether any of the given semaphores is an app worker
// concurrency semaphore.  every item of a connect app carries the app semaphore,
// so one exhausted app semaphore blocks the whole partition.
func hasAppSemaphore(sems []constraintapi.SemaphoreConstraint) bool {
	for _, s := range sems {
		if s.Kind() == constraintapi.SemaphoreKindApp {
			return true
		}
	}
	return false
}

func (q *queueProcessor) hasReusableCapacityLease(item *QueueItem, now time.Time) bool {
	if item.CapacityLease == nil {
		return false
	}

	// Allow enough time for ProcessItem to reach its first renewal tick, plus
	// the existing safety margin for scheduling and request latency.
	minimumTTL := q.CapacityLeaseExtendInterval + capacityLeaseRenewalGracePeriod
	return item.CapacityLease.LeaseID.Timestamp().After(now.Add(minimumTTL))
}

func (q *queueProcessor) semaphoreConstraintChecksDisabled(ctx context.Context, accountID uuid.UUID) bool {
	if q.DisableSemaphoreConstraintChecks == nil {
		return false
	}

	return q.DisableSemaphoreConstraintChecks(ctx, accountID)
}

func (q *queueProcessor) bypassArchivedWorkspaceAppSemaphore(
	ctx context.Context,
	accountID,
	workspaceID uuid.UUID,
	semaphores []constraintapi.Semaphore,
) bool {
	if q.BypassArchivedWorkspaceAppSemaphore == nil || !hasAppSemaphoreConfig(semaphores) {
		return false
	}

	return q.BypassArchivedWorkspaceAppSemaphore(ctx, accountID, workspaceID)
}

func hasAppSemaphoreConfig(semaphores []constraintapi.Semaphore) bool {
	for _, semaphore := range semaphores {
		if semaphore.Kind() == constraintapi.SemaphoreKindApp {
			return true
		}
	}
	return false
}

func hasNonAppSemaphore(semaphores []constraintapi.Semaphore) bool {
	for _, semaphore := range semaphores {
		if semaphore.Kind() != constraintapi.SemaphoreKindApp {
			return true
		}
	}
	return false
}

// hasManualSemaphore reports whether the item holds a function concurrency
// slot.  only the start item of a run carries one.
func hasManualSemaphore(semaphores []constraintapi.Semaphore) bool {
	for _, semaphore := range semaphores {
		if semaphore.Release == constraintapi.SemaphoreReleaseManual {
			return true
		}
	}
	return false
}

func constraintItemsFromBacklog(backlog *QueueBacklog, latestConstraints PartitionConstraintConfig) []constraintapi.ConstraintItem {
	constraints := []constraintapi.ConstraintItem{}

	// Account concurrency
	if latestConstraints.Concurrency.AccountConcurrency != NoConcurrencyLimit {
		constraints = append(constraints,
			constraintapi.ConstraintItem{
				Kind: constraintapi.ConstraintKindConcurrency,
				Concurrency: &constraintapi.ConcurrencyConstraint{
					Mode:  enums.ConcurrencyModeStep,
					Scope: enums.ConcurrencyScopeAccount,
				},
			},
		)
	}

	// Function concurrency
	if latestConstraints.Concurrency.FunctionConcurrency != NoConcurrencyLimit {
		constraints = append(constraints,
			constraintapi.ConstraintItem{
				Kind: constraintapi.ConstraintKindConcurrency,
				Concurrency: &constraintapi.ConcurrencyConstraint{
					Mode:  enums.ConcurrencyModeStep,
					Scope: enums.ConcurrencyScopeFn,
				},
			},
		)
	}

	if backlog.Throttle != nil && latestConstraints.Throttle != nil && backlog.Throttle.ThrottleKeyExpressionHash == latestConstraints.Throttle.ThrottleKeyExpressionHash {
		constraints = append(constraints, constraintapi.ConstraintItem{
			Kind: constraintapi.ConstraintKindThrottle,
			Throttle: &constraintapi.ThrottleConstraint{
				KeyExpressionHash: backlog.Throttle.ThrottleKeyExpressionHash,
				EvaluatedKeyHash:  backlog.Throttle.ThrottleKey,
			},
		})
	}

	if len(backlog.ConcurrencyKeys) > 0 {
		for _, bck := range backlog.ConcurrencyKeys {
			var found bool
			for _, cc := range latestConstraints.Concurrency.CustomConcurrencyKeys {
				if cc.Mode == bck.ConcurrencyMode && cc.Scope == bck.Scope && cc.HashedKeyExpression == bck.HashedKeyExpression {
					found = true
					break
				}
			}

			// If custom concurrency key from backlog is not used in latest constraints,
			// do not include in constraint check request
			if !found {
				continue
			}

			constraints = append(constraints, constraintapi.ConstraintItem{
				Kind: constraintapi.ConstraintKindConcurrency,
				Concurrency: &constraintapi.ConcurrencyConstraint{
					Mode:              bck.ConcurrencyMode,
					Scope:             bck.Scope,
					KeyExpressionHash: bck.HashedKeyExpression,
					EvaluatedKeyHash:  bck.HashedValue,
				},
			})
		}
	}

	return constraints
}
