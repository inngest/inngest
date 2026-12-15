package statestore

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strings"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution/state"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/oklog/ulid/v2"
)

const (
	// BackendLegacy identifies the legacy state backend in observability callbacks.
	BackendLegacy = "legacy"
	// BackendCanary identifies the canary state backend in observability callbacks.
	BackendCanary = "canary"
)

var (
	_ statev2.RunService               = (*CanaryRouter)(nil)
	_ statev2.FinalizationClaimAdapter = (*CanaryRouter)(nil)
	_ statev2.MetadataSizeIncrementer  = (*CanaryRouter)(nil)
)

// CanaryConfig configures a dual-store CanaryRouter for gradual migration
// between a Legacy RunService (e.g. Redis) and a Canary RunService (e.g.
// *statestore.Service).
type CanaryConfig struct {
	// Legacy is the existing production backend. Required.
	Legacy statev2.RunService
	// Canary is the new backend being rolled out. Required.
	Canary statev2.RunService
	// Percent returns the dynamic rollout percentage in [0, 100] for a run.
	// When nil, StaticPercent is used.
	Percent func(ctx context.Context, id statev2.ID) int
	// StaticPercent is the fixed rollout percentage in [0, 100] used when
	// Percent is nil.
	StaticPercent int
	// ShouldRouteCanary is an optional override evaluated after DenyAccounts
	// and AllowAccounts. When non-nil, its return value selects the preferred
	// backend instead of percentage hashing.
	ShouldRouteCanary func(ctx context.Context, id statev2.ID) bool
	// AllowAccounts forces runs for listed accounts to prefer Canary unless
	// also present in DenyAccounts.
	AllowAccounts map[uuid.UUID]struct{}
	// DenyAccounts forces runs for listed accounts to prefer Legacy. Takes
	// precedence over AllowAccounts, ShouldRouteCanary, and percentage routing.
	DenyAccounts map[uuid.UUID]struct{}
	// CheckBothOnIdempotency checks the secondary store via LookupIdempotency
	// before Create when Config.Idempotency is non-empty, preventing duplicate
	// runs across stores during a mixed rollout.
	CheckBothOnIdempotency bool
	// OnRoute is an optional observability callback invoked once per routed
	// operation with the operation name, serving backend, whether fallback was
	// used, and the returned error.
	OnRoute func(op string, backend string, fallback bool, err error)
}

// CanaryRouter routes statev2.RunService operations across a Legacy and Canary
// backend with deterministic per-run routing and transparent fallback so
// in-flight runs survive rollout ramp-ups and instant rollbacks.
type CanaryRouter struct {
	legacy                 statev2.RunService
	canary                 statev2.RunService
	percent                func(ctx context.Context, id statev2.ID) int
	staticPercent          int
	shouldRouteCanary      func(ctx context.Context, id statev2.ID) bool
	allowAccounts          map[uuid.UUID]struct{}
	denyAccounts           map[uuid.UUID]struct{}
	checkBothOnIdempotency bool
	onRoute                func(op string, backend string, fallback bool, err error)
}

// NewCanaryRouter validates cfg and returns a CanaryRouter.
func NewCanaryRouter(cfg CanaryConfig) (*CanaryRouter, error) {
	if cfg.Legacy == nil {
		return nil, errors.New("statestore: canary router requires non-nil Legacy backend")
	}
	if cfg.Canary == nil {
		return nil, errors.New("statestore: canary router requires non-nil Canary backend")
	}
	return &CanaryRouter{
		legacy:                 cfg.Legacy,
		canary:                 cfg.Canary,
		percent:                cfg.Percent,
		staticPercent:          cfg.StaticPercent,
		shouldRouteCanary:      cfg.ShouldRouteCanary,
		allowAccounts:          maps.Clone(cfg.AllowAccounts),
		denyAccounts:           maps.Clone(cfg.DenyAccounts),
		checkBothOnIdempotency: cfg.CheckBothOnIdempotency,
		onRoute:                cfg.OnRoute,
	}, nil
}

// PreferredBackend returns BackendCanary or BackendLegacy according to the
// current routing configuration for id.
func (r *CanaryRouter) PreferredBackend(ctx context.Context, id statev2.ID) string {
	if r.preferCanary(ctx, id) {
		return BackendCanary
	}
	return BackendLegacy
}

func (r *CanaryRouter) percentValue(ctx context.Context, id statev2.ID) int {
	if r.percent != nil {
		return r.percent(ctx, id)
	}
	return r.staticPercent
}

func (r *CanaryRouter) preferCanary(ctx context.Context, id statev2.ID) bool {
	if _, denied := r.denyAccounts[id.Tenant.AccountID]; denied {
		return false
	}
	if _, allowed := r.allowAccounts[id.Tenant.AccountID]; allowed {
		return true
	}
	if r.shouldRouteCanary != nil {
		return r.shouldRouteCanary(ctx, id)
	}
	pct := r.percentValue(ctx, id)
	if pct <= 0 {
		return false
	}
	if pct >= 100 {
		return true
	}
	return int(routeBucket(id.Tenant.AccountID, id.RunID)) < pct
}

func (r *CanaryRouter) preferCanaryForIdempotency(ctx context.Context, id statev2.ID, key string) bool {
	if _, denied := r.denyAccounts[id.Tenant.AccountID]; denied {
		return false
	}
	if _, allowed := r.allowAccounts[id.Tenant.AccountID]; allowed {
		return true
	}
	if r.shouldRouteCanary != nil {
		return r.shouldRouteCanary(ctx, id)
	}
	pct := r.percentValue(ctx, id)
	if pct <= 0 {
		return false
	}
	if pct >= 100 {
		return true
	}
	return int(routeIdemBucket(id.Tenant.AccountID, key)) < pct
}

func (r *CanaryRouter) backendsFor(ctx context.Context, id statev2.ID) (primary, secondary statev2.RunService, primaryName, secondaryName string) {
	if r.preferCanary(ctx, id) {
		return r.canary, r.legacy, BackendCanary, BackendLegacy
	}
	return r.legacy, r.canary, BackendLegacy, BackendCanary
}

func (r *CanaryRouter) record(op, backend string, fallback bool, err error) {
	if r.onRoute != nil {
		r.onRoute(op, backend, fallback, err)
	}
}

func isNotFound(err error) bool {
	if err == nil {
		return false
	}
	if statev2.IsRunNotFound(err) || errors.Is(err, state.ErrEventNotFound) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, statev2.ErrRunNotFound.Error()) ||
		strings.Contains(msg, statev2.ErrMetadataNotFound.Error()) ||
		strings.Contains(msg, state.ErrEventNotFound.Error())
}

func fnv64aFinalize(h uint64) uint64 {
	// SplitMix64 finalizer so sequential ULIDs distribute uniformly mod 100.
	h ^= h >> 30
	h *= 0xbf58476d1ce4e5b9
	h ^= h >> 27
	h *= 0x94d049bb133111eb
	h ^= h >> 31
	return h
}

func routeBucket(accountID uuid.UUID, runID ulid.ULID) uint64 {
	const (
		offset64 uint64 = 14695981039346656037
		prime64  uint64 = 1099511628211
	)
	var buf [32]byte
	copy(buf[:16], accountID[:])
	copy(buf[16:], runID[:])
	h := offset64
	for _, b := range buf {
		h ^= uint64(b)
		h *= prime64
	}
	return fnv64aFinalize(h) % 100
}

func routeIdemBucket(accountID uuid.UUID, key string) uint64 {
	const (
		offset64 uint64 = 14695981039346656037
		prime64  uint64 = 1099511628211
	)
	h := offset64
	for _, b := range accountID {
		h ^= uint64(b)
		h *= prime64
	}
	for i := 0; i < len(key); i++ {
		h ^= uint64(key[i])
		h *= prime64
	}
	return fnv64aFinalize(h) % 100
}

// locateRun determines which backend currently owns id. It checks the preferred
// backend first and falls back to the secondary backend if absent. When neither
// store contains the run, found is false and the preferred backend is returned.
func (r *CanaryRouter) locateRun(ctx context.Context, id statev2.ID) (target statev2.RunService, backendName string, fallback bool, found bool, err error) {
	primary, secondary, primaryName, secondaryName := r.backendsFor(ctx, id)

	ok, err := primary.Exists(ctx, id)
	if err != nil {
		return primary, primaryName, false, false, err
	}
	if ok {
		return primary, primaryName, false, true, nil
	}

	ok2, err2 := secondary.Exists(ctx, id)
	if err2 != nil {
		return secondary, secondaryName, true, false, err2
	}
	if ok2 {
		return secondary, secondaryName, true, true, nil
	}

	return primary, primaryName, false, false, nil
}

func callWithNotFoundFallback[T any](
	r *CanaryRouter,
	ctx context.Context,
	op string,
	id statev2.ID,
	call func(statev2.RunService) (T, error),
) (T, error) {
	primary, secondary, primaryName, secondaryName := r.backendsFor(ctx, id)

	res, err := call(primary)
	if !isNotFound(err) {
		r.record(op, primaryName, false, err)
		return res, err
	}

	res2, err2 := call(secondary)
	if !isNotFound(err2) {
		r.record(op, secondaryName, true, err2)
		return res2, err2
	}

	r.record(op, primaryName, false, err)
	return res, err
}

func readWithFallback[T any](
	r *CanaryRouter,
	ctx context.Context,
	op string,
	id statev2.ID,
	call func(statev2.RunService) (T, error),
	isEmpty func(T) bool,
) (T, error) {
	primary, secondary, primaryName, secondaryName := r.backendsFor(ctx, id)

	res, err := call(primary)
	if err != nil {
		if !isNotFound(err) {
			r.record(op, primaryName, false, err)
			return res, err
		}
		res2, err2 := call(secondary)
		if !isNotFound(err2) {
			r.record(op, secondaryName, true, err2)
			return res2, err2
		}
		r.record(op, primaryName, false, err)
		return res, err
	}

	if !isEmpty(res) {
		r.record(op, primaryName, false, nil)
		return res, nil
	}

	// Both backends return empty collections without error for missing runs.
	// Confirm whether primary owns the run before falling back to secondary.
	existsPrimary, exErr := primary.Exists(ctx, id)
	if exErr != nil {
		r.record(op, primaryName, false, exErr)
		return res, exErr
	}
	if existsPrimary {
		r.record(op, primaryName, false, nil)
		return res, nil
	}

	res2, err2 := call(secondary)
	if err2 != nil {
		if isNotFound(err2) {
			r.record(op, primaryName, false, nil)
			return res, nil
		}
		r.record(op, secondaryName, true, err2)
		return res2, err2
	}
	if !isEmpty(res2) {
		r.record(op, secondaryName, true, nil)
		return res2, nil
	}

	if r.onRoute != nil {
		if existsSecondary, exErr2 := secondary.Exists(ctx, id); exErr2 == nil && existsSecondary {
			r.record(op, secondaryName, true, nil)
			return res2, nil
		}
	}
	r.record(op, primaryName, false, nil)
	return res, nil
}

func mutateLocated[T any](
	r *CanaryRouter,
	ctx context.Context,
	op string,
	id statev2.ID,
	notFoundErr error,
	call func(statev2.RunService) (T, error),
) (T, error) {
	var zero T
	target, backendName, fallback, found, err := r.locateRun(ctx, id)
	if err != nil {
		r.record(op, backendName, fallback, err)
		return zero, err
	}
	if !found {
		r.record(op, backendName, false, notFoundErr)
		return zero, notFoundErr
	}
	res, err := call(target)
	r.record(op, backendName, fallback, err)
	return res, err
}

func (r *CanaryRouter) Create(ctx context.Context, s statev2.CreateState) (statev2.State, error) {
	primary, secondary, primaryName, secondaryName := r.backendsFor(ctx, s.Metadata.ID)

	if r.checkBothOnIdempotency && s.Metadata.Config.Idempotency != "" {
		entry, err := secondary.LookupIdempotency(ctx, s.Metadata.ID, s.Metadata.Config.Idempotency)
		if err != nil {
			r.record("Create", secondaryName, true, err)
			return statev2.State{}, err
		}
		if entry != nil {
			if entry.IsTombstone {
				st := tombstoneState(s.Metadata, entry.RunID)
				r.record("Create", secondaryName, true, state.ErrIdentifierTombstone)
				return st, state.ErrIdentifierTombstone
			}
			existingID := s.Metadata.ID
			existingID.RunID = entry.RunID
			existing, loadErr := secondary.LoadState(ctx, existingID)
			if loadErr == nil {
				r.record("Create", secondaryName, true, state.ErrIdentifierExists)
				return existing, state.ErrIdentifierExists
			}
			if isNotFound(loadErr) {
				st := tombstoneState(s.Metadata, entry.RunID)
				r.record("Create", secondaryName, true, state.ErrIdentifierExists)
				return st, state.ErrIdentifierExists
			}
			r.record("Create", secondaryName, true, loadErr)
			return statev2.State{}, loadErr
		}
	}

	st, err := primary.Create(ctx, s)
	r.record("Create", primaryName, false, err)
	return st, err
}

func (r *CanaryRouter) Migrate(ctx context.Context, s statev2.MigrateState) error {
	primary, _, primaryName, _ := r.backendsFor(ctx, s.Metadata.ID)
	err := primary.Migrate(ctx, s)
	r.record("Migrate", primaryName, false, err)
	return err
}

func (r *CanaryRouter) Delete(ctx context.Context, id statev2.ID, opts ...statev2.DeleteOption) error {
	primary, secondary, primaryName, secondaryName := r.backendsFor(ctx, id)

	ok, err := primary.Exists(ctx, id)
	if err != nil {
		r.record("Delete", primaryName, false, err)
		return err
	}
	if ok {
		delErr := primary.Delete(ctx, id, opts...)
		if isNotFound(delErr) {
			delErr2 := secondary.Delete(ctx, id, opts...)
			if !isNotFound(delErr2) {
				r.record("Delete", secondaryName, true, delErr2)
				return delErr2
			}
		}
		r.record("Delete", primaryName, false, delErr)
		return delErr
	}

	ok2, err2 := secondary.Exists(ctx, id)
	if err2 != nil {
		r.record("Delete", secondaryName, true, err2)
		return err2
	}
	if ok2 {
		delErr := secondary.Delete(ctx, id, opts...)
		r.record("Delete", secondaryName, true, delErr)
		return delErr
	}

	// Run does not exist in either store; delegate to primary (with fallback
	// on not-found) to preserve backend delete semantics such as pause cleanup.
	delErr := primary.Delete(ctx, id, opts...)
	if isNotFound(delErr) {
		delErr2 := secondary.Delete(ctx, id, opts...)
		if !isNotFound(delErr2) {
			r.record("Delete", secondaryName, true, delErr2)
			return delErr2
		}
	}
	r.record("Delete", primaryName, false, delErr)
	return delErr
}

func (r *CanaryRouter) Exists(ctx context.Context, id statev2.ID) (bool, error) {
	primary, secondary, primaryName, secondaryName := r.backendsFor(ctx, id)

	ok, err := primary.Exists(ctx, id)
	if err != nil {
		r.record("Exists", primaryName, false, err)
		return false, err
	}
	if ok {
		r.record("Exists", primaryName, false, nil)
		return true, nil
	}

	ok2, err2 := secondary.Exists(ctx, id)
	if err2 != nil {
		r.record("Exists", secondaryName, true, err2)
		return false, err2
	}
	if ok2 {
		r.record("Exists", secondaryName, true, nil)
		return true, nil
	}

	r.record("Exists", primaryName, false, nil)
	return false, nil
}

func (r *CanaryRouter) LookupIdempotency(ctx context.Context, id statev2.ID, key string) (*statev2.IdempotencyEntry, error) {
	primary, secondary, primaryName, secondaryName := r.backendsFor(ctx, id)
	if key == "" {
		r.record("LookupIdempotency", primaryName, false, nil)
		return nil, nil
	}

	ent, err := primary.LookupIdempotency(ctx, id, key)
	if err != nil {
		r.record("LookupIdempotency", primaryName, false, err)
		return nil, err
	}
	if ent != nil {
		r.record("LookupIdempotency", primaryName, false, nil)
		return ent, nil
	}

	ent2, err2 := secondary.LookupIdempotency(ctx, id, key)
	if err2 != nil {
		r.record("LookupIdempotency", secondaryName, true, err2)
		return nil, err2
	}
	if ent2 != nil {
		r.record("LookupIdempotency", secondaryName, true, nil)
		return ent2, nil
	}

	r.record("LookupIdempotency", primaryName, false, nil)
	return nil, nil
}

func (r *CanaryRouter) LoadMetadata(ctx context.Context, id statev2.ID, opts ...statev2.LoadMetadataOption) (statev2.Metadata, error) {
	return callWithNotFoundFallback(r, ctx, "LoadMetadata", id, func(svc statev2.RunService) (statev2.Metadata, error) {
		return svc.LoadMetadata(ctx, id, opts...)
	})
}

func (r *CanaryRouter) LoadEvents(ctx context.Context, id statev2.ID) ([]json.RawMessage, error) {
	return callWithNotFoundFallback(r, ctx, "LoadEvents", id, func(svc statev2.RunService) ([]json.RawMessage, error) {
		return svc.LoadEvents(ctx, id)
	})
}

func (r *CanaryRouter) LoadState(ctx context.Context, id statev2.ID) (statev2.State, error) {
	return callWithNotFoundFallback(r, ctx, "LoadState", id, func(svc statev2.RunService) (statev2.State, error) {
		return svc.LoadState(ctx, id)
	})
}

func (r *CanaryRouter) LoadSteps(ctx context.Context, id statev2.ID) (map[string]json.RawMessage, error) {
	return readWithFallback(r, ctx, "LoadSteps", id,
		func(svc statev2.RunService) (map[string]json.RawMessage, error) {
			return svc.LoadSteps(ctx, id)
		},
		func(m map[string]json.RawMessage) bool { return len(m) == 0 },
	)
}

func (r *CanaryRouter) LoadStepInputs(ctx context.Context, id statev2.ID) (map[string]json.RawMessage, error) {
	return readWithFallback(r, ctx, "LoadStepInputs", id,
		func(svc statev2.RunService) (map[string]json.RawMessage, error) {
			return svc.LoadStepInputs(ctx, id)
		},
		func(m map[string]json.RawMessage) bool { return len(m) == 0 },
	)
}

func (r *CanaryRouter) LoadStepsWithIDs(ctx context.Context, id statev2.ID, stepIDs []string) (map[string]json.RawMessage, error) {
	return readWithFallback(r, ctx, "LoadStepsWithIDs", id,
		func(svc statev2.RunService) (map[string]json.RawMessage, error) {
			return svc.LoadStepsWithIDs(ctx, id, stepIDs)
		},
		func(m map[string]json.RawMessage) bool { return len(m) == 0 },
	)
}

func (r *CanaryRouter) LoadStack(ctx context.Context, id statev2.ID) ([]string, error) {
	return readWithFallback(r, ctx, "LoadStack", id,
		func(svc statev2.RunService) ([]string, error) {
			return svc.LoadStack(ctx, id)
		},
		func(s []string) bool { return len(s) == 0 },
	)
}

func (r *CanaryRouter) LoadPending(ctx context.Context, id statev2.ID) ([]string, error) {
	return readWithFallback(r, ctx, "LoadPending", id,
		func(svc statev2.RunService) ([]string, error) {
			return svc.LoadPending(ctx, id)
		},
		func(s []string) bool { return len(s) == 0 },
	)
}

func (r *CanaryRouter) LoadDefers(ctx context.Context, id statev2.ID) (map[string]statev2.Defer, error) {
	return readWithFallback(r, ctx, "LoadDefers", id,
		func(svc statev2.RunService) (map[string]statev2.Defer, error) {
			return svc.LoadDefers(ctx, id)
		},
		func(m map[string]statev2.Defer) bool { return len(m) == 0 },
	)
}

func (r *CanaryRouter) LoadDefersMeta(ctx context.Context, id statev2.ID) (map[string]statev2.DeferMeta, error) {
	return readWithFallback(r, ctx, "LoadDefersMeta", id,
		func(svc statev2.RunService) (map[string]statev2.DeferMeta, error) {
			return svc.LoadDefersMeta(ctx, id)
		},
		func(m map[string]statev2.DeferMeta) bool { return len(m) == 0 },
	)
}

func (r *CanaryRouter) LoadInboxWaits(ctx context.Context, id statev2.ID) (statev2.InboxWaitSet, error) {
	return readWithFallback(r, ctx, "LoadInboxWaits", id,
		func(svc statev2.RunService) (statev2.InboxWaitSet, error) {
			return svc.LoadInboxWaits(ctx, id)
		},
		func(ws statev2.InboxWaitSet) bool {
			return len(ws.Waits) == 0 && len(ws.Closed) == 0 && len(ws.Answered) == 0
		},
	)
}

func (r *CanaryRouter) UpdateMetadata(ctx context.Context, id statev2.ID, config statev2.MutableConfig) error {
	_, err := callWithNotFoundFallback(r, ctx, "UpdateMetadata", id, func(svc statev2.RunService) (struct{}, error) {
		return struct{}{}, svc.UpdateMetadata(ctx, id, config)
	})
	return err
}

func (r *CanaryRouter) SaveStep(ctx context.Context, id statev2.ID, stepID string, data []byte) (bool, error) {
	return callWithNotFoundFallback(r, ctx, "SaveStep", id, func(svc statev2.RunService) (bool, error) {
		return svc.SaveStep(ctx, id, stepID, data)
	})
}

func (r *CanaryRouter) ConsumePause(ctx context.Context, p state.Pause, opts state.ConsumePauseOpts) (state.ConsumePauseResult, error) {
	if p.DataKey == "" {
		return state.ConsumePauseResult{DidConsume: true}, nil
	}
	id := statev2.IDFromPause(p)
	// Locate the owning store first so rolling back from canary to legacy does
	// not trigger the legacy adapter's retry backoff on a run hosted in canary.
	return mutateLocated(r, ctx, "ConsumePause", id, statev2.ErrRunNotFound, func(svc statev2.RunService) (state.ConsumePauseResult, error) {
		return svc.ConsumePause(ctx, p, opts)
	})
}

func (r *CanaryRouter) SaveInboxMessage(ctx context.Context, id statev2.ID, msg statev2.InboxMessage) (*statev2.InboxWake, error) {
	return callWithNotFoundFallback(r, ctx, "SaveInboxMessage", id, func(svc statev2.RunService) (*statev2.InboxWake, error) {
		return svc.SaveInboxMessage(ctx, id, msg)
	})
}

func (r *CanaryRouter) IncrementMetadataSize(ctx context.Context, id statev2.ID, delta int) error {
	_, err := mutateLocated(r, ctx, "IncrementMetadataSize", id, statev2.ErrRunNotFound, func(svc statev2.RunService) (struct{}, error) {
		return struct{}{}, statev2.TryIncrementMetadataSize(ctx, svc, id, delta)
	})
	return err
}

func (r *CanaryRouter) SavePending(ctx context.Context, id statev2.ID, pending []string) error {
	_, err := mutateLocated(r, ctx, "SavePending", id, statev2.ErrRunNotFound, func(svc statev2.RunService) (struct{}, error) {
		return struct{}{}, svc.SavePending(ctx, id, pending)
	})
	return err
}

func (r *CanaryRouter) SaveDefer(ctx context.Context, id statev2.ID, d statev2.Defer) error {
	_, err := mutateLocated(r, ctx, "SaveDefer", id, statev2.ErrRunNotFound, func(svc statev2.RunService) (struct{}, error) {
		return struct{}{}, svc.SaveDefer(ctx, id, d)
	})
	return err
}

func (r *CanaryRouter) SetDeferStatus(ctx context.Context, id statev2.ID, hashedID string, status enums.DeferStatus) error {
	_, err := mutateLocated(r, ctx, "SetDeferStatus", id, statev2.ErrRunNotFound, func(svc statev2.RunService) (struct{}, error) {
		return struct{}{}, svc.SetDeferStatus(ctx, id, hashedID, status)
	})
	return err
}

func (r *CanaryRouter) SaveRejectedDefer(ctx context.Context, id statev2.ID, fnSlug string, hashedID string) error {
	_, err := mutateLocated(r, ctx, "SaveRejectedDefer", id, statev2.ErrRunNotFound, func(svc statev2.RunService) (struct{}, error) {
		return struct{}{}, svc.SaveRejectedDefer(ctx, id, fnSlug, hashedID)
	})
	return err
}

func (r *CanaryRouter) RecordInboxWait(ctx context.Context, id statev2.ID, wait statev2.InboxWait) (*statev2.InboxWake, error) {
	return mutateLocated(r, ctx, "RecordInboxWait", id, statev2.ErrRunNotFound, func(svc statev2.RunService) (*statev2.InboxWake, error) {
		return svc.RecordInboxWait(ctx, id, wait)
	})
}

func (r *CanaryRouter) TimeoutInboxWait(ctx context.Context, id statev2.ID, inbox string, waitID string, data []byte) (*statev2.InboxWake, error) {
	return mutateLocated(r, ctx, "TimeoutInboxWait", id, nil, func(svc statev2.RunService) (*statev2.InboxWake, error) {
		return svc.TimeoutInboxWait(ctx, id, inbox, waitID, data)
	})
}

func (r *CanaryRouter) CloseInbox(ctx context.Context, id statev2.ID, closing statev2.InboxClose) (*statev2.InboxWake, bool, error) {
	target, backendName, fallback, found, err := r.locateRun(ctx, id)
	if err != nil {
		r.record("CloseInbox", backendName, fallback, err)
		return nil, false, err
	}
	if !found {
		r.record("CloseInbox", backendName, false, statev2.ErrRunNotFound)
		return nil, false, statev2.ErrRunNotFound
	}
	wake, hasPending, err := target.CloseInbox(ctx, id, closing)
	r.record("CloseInbox", backendName, fallback, err)
	return wake, hasPending, err
}

func (r *CanaryRouter) DeleteInboxWait(ctx context.Context, id statev2.ID, inbox string, waitID string) error {
	_, err := mutateLocated(r, ctx, "DeleteInboxWait", id, nil, func(svc statev2.RunService) (struct{}, error) {
		return struct{}{}, svc.DeleteInboxWait(ctx, id, inbox, waitID)
	})
	return err
}

func (r *CanaryRouter) ClaimFinalization(ctx context.Context, md statev2.Metadata) (statev2.FinalizationClaim, error) {
	primary, secondary, primaryName, secondaryName := r.backendsFor(ctx, md.ID)

	// prefer whichever backend contains the live run so concurrent finalizers
	// serialize on the same store even across rollout percentage changes.
	ok, err := primary.Exists(ctx, md.ID)
	if err != nil {
		r.record("ClaimFinalization", primaryName, false, err)
		return statev2.FinalizationClaim{}, err
	}
	if ok {
		claim, _, claimErr := statev2.TryClaimFinalization(ctx, primary, md)
		r.record("ClaimFinalization", primaryName, false, claimErr)
		return claim, claimErr
	}

	ok2, err2 := secondary.Exists(ctx, md.ID)
	if err2 != nil {
		r.record("ClaimFinalization", secondaryName, true, err2)
		return statev2.FinalizationClaim{}, err2
	}
	if ok2 {
		claim, _, claimErr := statev2.TryClaimFinalization(ctx, secondary, md)
		r.record("ClaimFinalization", secondaryName, true, claimErr)
		return claim, claimErr
	}

	// neither store contains a live run.  When an explicit idempotency key is set,
	// locate an existing idempotency/tombstone entry or hash on (AccountID, key)
	// so distinct RunIDs sharing an explicit key serialize on the same backend.
	if md.Config.Idempotency != "" {
		ent, lErr := primary.LookupIdempotency(ctx, md.ID, md.Config.Idempotency)
		if lErr != nil {
			r.record("ClaimFinalization", primaryName, false, lErr)
			return statev2.FinalizationClaim{}, lErr
		}
		if ent != nil {
			claim, _, claimErr := statev2.TryClaimFinalization(ctx, primary, md)
			r.record("ClaimFinalization", primaryName, false, claimErr)
			return claim, claimErr
		}

		ent2, lErr2 := secondary.LookupIdempotency(ctx, md.ID, md.Config.Idempotency)
		if lErr2 != nil {
			r.record("ClaimFinalization", secondaryName, true, lErr2)
			return statev2.FinalizationClaim{}, lErr2
		}
		if ent2 != nil {
			claim, _, claimErr := statev2.TryClaimFinalization(ctx, secondary, md)
			r.record("ClaimFinalization", secondaryName, true, claimErr)
			return claim, claimErr
		}

		target := r.legacy
		targetName := BackendLegacy
		if r.preferCanaryForIdempotency(ctx, md.ID, md.Config.Idempotency) {
			target = r.canary
			targetName = BackendCanary
		}
		claim, _, claimErr := statev2.TryClaimFinalization(ctx, target, md)
		r.record("ClaimFinalization", targetName, targetName != primaryName, claimErr)
		return claim, claimErr
	}

	claim, _, claimErr := statev2.TryClaimFinalization(ctx, primary, md)
	r.record("ClaimFinalization", primaryName, false, claimErr)
	return claim, claimErr
}
