package redis_state

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/enums"
	statev1 "github.com/inngest/inngest/pkg/execution/state"
	"github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
	"github.com/inngest/inngest/pkg/util"
	"github.com/oklog/ulid/v2"
	"github.com/redis/rueidis"
)

const releaseFinalizationClaimLua = `
if redis.call("GET", KEYS[1]) == ARGV[1] then
	return redis.call("DEL", KEYS[1])
end
return 0
`

const cleanupOldIdempotencyKeyLua = `
if redis.call("GET", KEYS[1]) == ARGV[1] and redis.call("TTL", KEYS[1]) == -1 then
	return redis.call("DEL", KEYS[1])
end
return 0
`

var (
	releaseFinalizationClaimScript = NewClusterLuaScript(releaseFinalizationClaimLua)
	cleanupOldIdempotencyKeyScript = NewClusterLuaScript(cleanupOldIdempotencyKeyLua)
)

func MustRunServiceV2(m statev1.Manager, opts ...MgrV2Opt) state.RunService {
	o := &mgrV2Opts{}
	for _, apply := range opts {
		apply(o)
	}

	v2, err := runServiceV2(m, *o)
	if err != nil {
		panic(err)
	}

	return v2
}

func runServiceV2(m statev1.Manager, opts mgrV2Opts) (state.RunService, error) {
	mgr, ok := m.(*mgr)
	if !ok {
		return nil, fmt.Errorf("cannot convert %T into type redis_state.*mgr", m)
	}

	v2 := v2{mgr: mgr, disabledRetries: opts.disabledRetries}
	return v2, nil
}

type (
	MgrV2Opt  func(o *mgrV2Opts)
	mgrV2Opts struct {
		disabledRetries bool
	}
)

func WithDisabledRetries() MgrV2Opt {
	return func(o *mgrV2Opts) {
		o.disabledRetries = true
	}
}

type v2 struct {
	mgr             *mgr
	disabledRetries bool
}

// Create creates new state in the store for the given run ID.
func (v v2) Create(ctx context.Context, s state.CreateState) (state.State, error) {
	// Supplying both representations is a caller bug. Reject the request rather
	// than choosing one and risking inconsistent durable state. The legacy Events
	// representation and this guard will be removed after all callers migrate.
	if len(s.Events) > 0 && s.SerializedEvents.Len() > 0 {
		return state.State{}, fmt.Errorf("create state contains raw and immutable event payloads")
	}
	rawEvents := s.MaterializeEvents()
	batchData := make([]map[string]any, len(rawEvents))
	for n, evt := range rawEvents {
		data := map[string]any{}
		if err := json.Unmarshal(evt, &data); err != nil {
			return state.State{}, err
		}
		batchData[n] = data
	}
	st, err := v.mgr.New(ctx, statev1.Input{
		Identifier: statev1.Identifier{
			RunID:                 s.Metadata.ID.RunID,
			WorkflowID:            s.Metadata.ID.FunctionID,
			WorkflowVersion:       s.Metadata.Config.FunctionVersion,
			EventID:               s.Metadata.Config.EventID(),
			EventIDs:              s.Metadata.Config.EventIDs,
			Key:                   s.Metadata.Config.Idempotency,
			AccountID:             s.Metadata.ID.Tenant.AccountID,
			WorkspaceID:           s.Metadata.ID.Tenant.EnvID,
			AppID:                 s.Metadata.ID.Tenant.AppID,
			OriginalRunID:         s.Metadata.Config.OriginalRunID,
			ReplayID:              s.Metadata.Config.ReplayID,
			PriorityFactor:        s.Metadata.Config.PriorityFactor,
			CustomConcurrencyKeys: s.Metadata.Config.CustomConcurrencyKeys,
			Semaphores:            s.Metadata.Config.Semaphores,
			SemaphoreOwner:        s.Metadata.Config.SemaphoreOwner,
			BatchID:               s.Metadata.Config.BatchID,
		},
		EventBatchData: batchData,
		Context:        s.Metadata.Config.Context,
		SpanID:         s.Metadata.Config.SpanID,
		Steps:          s.Steps,
		StepInputs:     s.StepInputs,
		RequestVersion: &s.Metadata.Config.RequestVersion,
		ScheduledAt:    s.Metadata.Config.ScheduledAt,
	})
	switch err {
	case nil:
		// no-op continue
	case statev1.ErrIdentifierExists:
		s.Metadata.ID.RunID = st.RunID()
		// NOTE:  Idempotency keys are non-transactional, so we want to retry this LoadState
		// call up to 3 times, to ensure that the original thread between saving idempotency
		// keys and saving state is set.
		st, err := util.WithRetry(
			ctx,
			"load-state",
			func(ctx context.Context) (state.State, error) {
				return v.LoadState(ctx, s.Metadata.ID)
			},
			util.RetryConf{
				MaxAttempts:    3,
				InitialBackoff: 25 * time.Millisecond,
				MaxBackoff:     150 * time.Millisecond,
			},
		)
		if err != nil {
			// If the run already completed and was GC'd, we still know the
			// identifier exists.  Return ErrIdentifierExists with whatever
			// metadata we have (the run ID was already extracted above).
			return state.State{Metadata: s.Metadata}, statev1.ErrIdentifierExists
		}
		return st, statev1.ErrIdentifierExists
	case statev1.ErrIdentifierTombstone:
		s.Metadata.ID.RunID = st.RunID()
		return state.State{Metadata: s.Metadata}, statev1.ErrIdentifierTombstone
	default:
		return state.State{}, err
	}

	// XXX: We do the exact same size calculations done in `mgr.New` to return a v2 state without changing the v1 interface.
	var stepsByt []byte
	if len(s.Steps) > 0 {
		stepsByt, err = json.Marshal(s.Steps)
		if err != nil {
			return state.State{}, fmt.Errorf("error storing run state in redis when marshalling steps: %w", err)
		}
	}

	var stepInputsByt []byte
	if len(s.StepInputs) > 0 {
		stepInputsByt, err = json.Marshal(s.StepInputs)
		if err != nil {
			return state.State{}, fmt.Errorf("error storing run state in redis when marshalling step inputs: %w", err)
		}
	}

	events, err := json.Marshal(batchData)
	if err != nil {
		return state.State{}, fmt.Errorf("error storing run state in redis when marshalling batchData: %w", err)
	}

	metadata := s.Metadata
	metadata.ID = state.ID{
		// Set the returned run ID from the state manager
		RunID:      st.RunID(),
		FunctionID: s.Metadata.ID.FunctionID,
		Tenant: state.Tenant{
			AppID:     s.Metadata.ID.Tenant.AppID,
			EnvID:     s.Metadata.ID.Tenant.EnvID,
			AccountID: s.Metadata.ID.Tenant.AccountID,
		},
	}
	stateSize := len(events) + len(stepsByt) + len(stepInputsByt)
	metadata.Metrics = state.RunMetrics{
		EventSize: len(events),
		StateSize: stateSize,
		StepCount: len(s.Steps),
	}

	metrics.IncrStateWrittenCounter(ctx, stateSize, metrics.CounterOpt{
		PkgName: "redis_state",
		Tags: map[string]any{
			"account_id": s.Metadata.ID.Tenant.AccountID,
		},
	})
	metrics.HistogramStateWrittenCounter(ctx, int64(stateSize), metrics.HistogramOpt{
		PkgName: "redis_state",
	})

	steps := make(map[string]json.RawMessage)
	for _, step := range s.Steps {
		if data, err := json.Marshal(step.Data); err == nil {
			steps[step.ID] = json.RawMessage(data)
		}
	}

	return state.State{Metadata: metadata, Events: rawEvents, Steps: steps}, nil
}

func (v v2) Migrate(ctx context.Context, s state.MigrateState) error {
	id := s.Metadata.ID
	cfg := s.Metadata.Config
	v1id := statev1.Identifier{
		RunID:                 id.RunID,
		WorkflowID:            id.FunctionID,
		WorkflowVersion:       cfg.FunctionVersion,
		EventID:               cfg.EventID(),
		EventIDs:              cfg.EventIDs,
		Key:                   cfg.Idempotency,
		AccountID:             id.Tenant.AccountID,
		WorkspaceID:           id.Tenant.EnvID,
		AppID:                 id.Tenant.AppID,
		OriginalRunID:         cfg.OriginalRunID,
		ReplayID:              cfg.ReplayID,
		PriorityFactor:        cfg.PriorityFactor,
		CustomConcurrencyKeys: cfg.CustomConcurrencyKeys,
		Semaphores:            cfg.Semaphores,
		SemaphoreOwner:        cfg.SemaphoreOwner,
		BatchID:               cfg.BatchID,
	}

	fnRunState := v.mgr.s.FunctionRunState()
	client, isSharded := fnRunState.Client(ctx, id.Tenant.AccountID, id.RunID)

	eventsKey := fnRunState.kg.Events(ctx, isSharded, id.FunctionID, id.RunID)
	actionsKey := fnRunState.kg.Actions(ctx, isSharded, id.FunctionID, id.RunID)
	stackKey := fnRunState.kg.Stack(ctx, isSharded, id.RunID)
	inputsKey := fnRunState.kg.ActionInputs(ctx, isSharded, v1id)
	metadataKey := fnRunState.kg.RunMetadata(ctx, isSharded, id.RunID)
	pendingKey := fnRunState.kg.Pending(ctx, isSharded, v1id)
	defersMetaKey := fnRunState.kg.DefersMeta(ctx, isSharded, id.FunctionID, id.RunID)
	defersInputKey := fnRunState.kg.DefersInput(ctx, isSharded, id.FunctionID, id.RunID)
	defersControlMetaKey := fnRunState.kg.DefersControlMeta(ctx, isSharded, id.FunctionID, id.RunID)

	eventsBlob, err := json.Marshal(s.Events)
	if err != nil {
		return fmt.Errorf("redis_state: migrate marshal events: %w", err)
	}

	if err := client.Do(ctx, func(c rueidis.Client) rueidis.Completed {
		return c.B().Set().Key(eventsKey).Value(rueidis.BinaryString(eventsBlob)).Build()
	}).Error(); err != nil {
		return fmt.Errorf("redis_state: migrate events: %w", err)
	}

	if len(s.Steps) > 0 {
		if err := client.Do(ctx, func(c rueidis.Client) rueidis.Completed {
			partial := c.B().Hset().Key(actionsKey).FieldValue()
			for stepID, data := range s.Steps {
				partial = partial.FieldValue(stepID, rueidis.BinaryString(data))
			}
			return partial.Build()
		}).Error(); err != nil {
			return fmt.Errorf("redis_state: migrate steps: %w", err)
		}
	}

	if len(s.StepInputs) > 0 {
		if err := client.Do(ctx, func(c rueidis.Client) rueidis.Completed {
			partial := c.B().Hset().Key(inputsKey).FieldValue()
			for stepID, data := range s.StepInputs {
				partial = partial.FieldValue(stepID, rueidis.BinaryString(data))
			}
			return partial.Build()
		}).Error(); err != nil {
			return fmt.Errorf("redis_state: migrate step inputs: %w", err)
		}
	}

	if len(s.Stack) > 0 {
		if err := client.Do(ctx, func(c rueidis.Client) rueidis.Completed {
			return c.B().Del().Key(stackKey).Build()
		}).Error(); err != nil {
			return fmt.Errorf("redis_state: migrate reset stack: %w", err)
		}
		if err := client.Do(ctx, func(c rueidis.Client) rueidis.Completed {
			return c.B().Rpush().Key(stackKey).Element(s.Stack...).Build()
		}).Error(); err != nil {
			return fmt.Errorf("redis_state: migrate stack: %w", err)
		}
	}

	if len(s.PendingSteps) > 0 {
		if err := client.Do(ctx, func(c rueidis.Client) rueidis.Completed {
			return c.B().Del().Key(pendingKey).Build()
		}).Error(); err != nil {
			return fmt.Errorf("redis_state: migrate reset pending: %w", err)
		}
		if err := client.Do(ctx, func(c rueidis.Client) rueidis.Completed {
			return c.B().Sadd().Key(pendingKey).Member(s.PendingSteps...).Build()
		}).Error(); err != nil {
			return fmt.Errorf("redis_state: migrate pending: %w", err)
		}
	}

	if len(s.Defers) > 0 {
		var metaHashedIDs []string
		var metaValues []string
		var inputHashedIDs []string
		var inputValues []string
		var controlHashedIDs []string
		var controlValues []string
		for hashedID, d := range s.Defers {
			metaJSON, err := json.Marshal(deferMeta{
				FnSlug:         d.FnSlug,
				HashedID:       d.HashedID,
				ScheduleStatus: int(d.ScheduleStatus),
			})
			if err != nil {
				return fmt.Errorf("redis_state: migrate marshal defer meta %s: %w", hashedID, err)
			}
			metaHashedIDs = append(metaHashedIDs, hashedID)
			metaValues = append(metaValues, string(metaJSON))
			if len(d.Input) > 0 {
				inputHashedIDs = append(inputHashedIDs, hashedID)
				inputValues = append(inputValues, string(d.Input))
			}
			if len(d.Meta) > 0 {
				controlHashedIDs = append(controlHashedIDs, hashedID)
				controlValues = append(controlValues, string(d.Meta))
			}
		}
		if err := client.Do(ctx, func(c rueidis.Client) rueidis.Completed {
			partial := c.B().Hset().Key(defersMetaKey).FieldValue()
			for i, h := range metaHashedIDs {
				partial = partial.FieldValue(h, metaValues[i])
			}
			return partial.Build()
		}).Error(); err != nil {
			return fmt.Errorf("redis_state: migrate defers meta: %w", err)
		}
		if len(inputHashedIDs) > 0 {
			if err := client.Do(ctx, func(c rueidis.Client) rueidis.Completed {
				partial := c.B().Hset().Key(defersInputKey).FieldValue()
				for i, h := range inputHashedIDs {
					partial = partial.FieldValue(h, inputValues[i])
				}
				return partial.Build()
			}).Error(); err != nil {
				return fmt.Errorf("redis_state: migrate defers input: %w", err)
			}
		}
		if len(controlHashedIDs) > 0 {
			if err := client.Do(ctx, func(c rueidis.Client) rueidis.Completed {
				partial := c.B().Hset().Key(defersControlMetaKey).FieldValue()
				for i, h := range controlHashedIDs {
					partial = partial.FieldValue(h, controlValues[i])
				}
				return partial.Build()
			}).Error(); err != nil {
				return fmt.Errorf("redis_state: migrate defers control meta: %w", err)
			}
		}
	}

	if len(s.InboxWaits.Waits) > 0 || len(s.InboxWaits.Closed) > 0 {
		inboxWaitsKey := fnRunState.kg.InboxWaits(ctx, isSharded, id.FunctionID, id.RunID)

		records := make([]string, 0, len(s.InboxWaits.Waits))
		for _, wait := range s.InboxWaits.Waits {
			record, err := json.Marshal(wait)
			if err != nil {
				return fmt.Errorf("redis_state: migrate marshal inbox wait %s: %w", wait.ID, err)
			}
			records = append(records, string(record))
		}

		if err := client.Do(ctx, func(c rueidis.Client) rueidis.Completed {
			partial := c.B().Hset().Key(inboxWaitsKey).FieldValue()
			for n, wait := range s.InboxWaits.Waits {
				partial = partial.FieldValue(wait.Inbox, records[n])
			}
			for _, inbox := range s.InboxWaits.Closed {
				partial = partial.FieldValue(inbox+inboxClosedSuffix, "1")
			}
			return partial.Build()
		}).Error(); err != nil {
			return fmt.Errorf("redis_state: migrate inbox waits: %w", err)
		}
	}

	var startedAtMS int64
	if !cfg.StartedAt.IsZero() {
		startedAtMS = cfg.StartedAt.UnixMilli()
	}
	var scheduledAtMS int64
	if !cfg.ScheduledAt.IsZero() {
		scheduledAtMS = cfg.ScheduledAt.UnixMilli()
	}
	md := runMetadata{
		Identifier:                v1id,
		Status:                    enums.RunStatusRunning,
		StateSize:                 s.Metadata.Metrics.StateSize,
		EventSize:                 s.Metadata.Metrics.EventSize,
		StepCount:                 s.Metadata.Metrics.StepCount,
		MetadataSize:              s.Metadata.Metrics.MetadataSize,
		Version:                   currentVersion,
		RequestVersion:            cfg.RequestVersion,
		Context:                   cfg.Context,
		DisableImmediateExecution: cfg.ForceStepPlan,
		SpanID:                    cfg.SpanID,
		StartedAt:                 startedAtMS,
		ScheduledAt:               scheduledAtMS,
		HasAI:                     cfg.HasAI,
	}

	mdMap := md.Map()
	mdFields := make(map[string]string, len(mdMap))
	for k, val := range mdMap {
		if k == "id" || k == "ctx" {
			enc, err := json.Marshal(val)
			if err != nil {
				return fmt.Errorf("redis_state: migrate marshal metadata field %s: %w", k, err)
			}
			mdFields[k] = string(enc)
		} else {
			mdFields[k] = fmt.Sprintf("%v", val)
		}
	}
	if err := client.Do(ctx, func(c rueidis.Client) rueidis.Completed {
		partial := c.B().Hset().Key(metadataKey).FieldValue()
		for k, strVal := range mdFields {
			partial = partial.FieldValue(k, strVal)
		}
		return partial.Build()
	}).Error(); err != nil {
		return fmt.Errorf("redis_state: migrate metadata: %w", err)
	}
	return nil
}

func (v v2) LookupIdempotency(ctx context.Context, id state.ID, key string) (*state.IdempotencyEntry, error) {
	fnRunState := v.mgr.s.FunctionRunState()
	client, isSharded := fnRunState.Client(ctx, id.Tenant.AccountID, id.RunID)
	v1id := statev1.Identifier{
		Key:        key,
		WorkflowID: id.FunctionID,
		AccountID:  id.Tenant.AccountID,
	}
	redisKey := fnRunState.kg.Idempotency(ctx, isSharded, v1id)

	val, err := client.Do(ctx, func(c rueidis.Client) rueidis.Completed {
		return c.B().Get().Key(redisKey).Build()
	}).ToString()
	if err == rueidis.Nil {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("redis_state: lookup idempotency: %w", err)
	}

	entry := &state.IdempotencyEntry{}
	if len(val) > 0 && val[0] == consts.FunctionIdempotencyTombstone {
		entry.IsTombstone = true
		val = val[1:]
		if val == "" {
			deleted, err := cleanupOldIdempotencyKeyScript.Exec(
				ctx,
				client,
				[]string{redisKey},
				[]string{string(consts.FunctionIdempotencyTombstone)},
			).AsInt64()
			if err != nil {
				logger.StdlibLogger(ctx).Warn(
					"failed to clean up old idempotency key",
					"error", err,
					"redis_key", redisKey,
				)
				return entry, nil
			}
			if deleted == 1 {
				logger.StdlibLogger(ctx).Warn(
					"deleted old idempotency key with no TTL",
					"redis_key", redisKey,
				)
				return nil, nil
			}
			return entry, nil
		}
	}
	runID, err := ulid.Parse(val)
	if err != nil {
		return nil, fmt.Errorf("redis_state: parse idempotency runID: %w", err)
	}
	entry.RunID = runID
	return entry, nil
}

// Delete deletes state, metadata, and - when pauses are included - associated pauses
// for the run from the store.  Nothing referencing the run should exist in the state
// store after.
func (v v2) Delete(ctx context.Context, id state.ID, opts ...state.DeleteOption) error {
	return v.mgr.Delete(ctx, statev1.Identifier{
		RunID:       id.RunID,
		WorkflowID:  id.FunctionID,
		AccountID:   id.Tenant.AccountID,
		WorkspaceID: id.Tenant.EnvID,
	}, opts...)
}

// ClaimFinalization claims finish-effect emission for a run using Redis SET NX.
// The Redis key layout is intentionally kept inside this adapter so the
// executor depends only on the state/v2 finalization-claim contract.
func (v v2) ClaimFinalization(ctx context.Context, md state.Metadata) (state.FinalizationClaim, error) {
	r, key := v.finalizationClaimHandle(ctx, md)
	claimToken := uuid.NewString()

	res, err := r.Do(ctx, func(client rueidis.Client) rueidis.Completed {
		return client.B().
			Set().
			Key(key).
			Value(claimToken).
			Nx().
			Ex(consts.FunctionIdempotencyPeriod).
			Build()
	}).ToString()
	if err == rueidis.Nil {
		return state.NewFinalizationClaim(false, nil), nil
	}
	if err != nil {
		return state.NewFinalizationClaim(false, nil), fmt.Errorf("error claiming finalization: %w", err)
	}

	if res != "OK" {
		return state.NewFinalizationClaim(false, nil), nil
	}

	return state.NewFinalizationClaim(true, func(ctx context.Context) error {
		if err := releaseFinalizationClaimScript.Exec(ctx, r, []string{key}, []string{claimToken}).Error(); err != nil {
			return fmt.Errorf("error releasing finalization claim: %w", err)
		}
		return nil
	}), nil
}

func (v v2) finalizationClaimHandle(ctx context.Context, md state.Metadata) (RetriableClient, string) {
	fnRunState := v.mgr.s.FunctionRunState()
	v1id := statev1.Identifier{
		RunID:       md.ID.RunID,
		WorkflowID:  md.ID.FunctionID,
		AccountID:   md.ID.Tenant.AccountID,
		WorkspaceID: md.ID.Tenant.EnvID,
		AppID:       md.ID.Tenant.AppID,
		Key:         md.Config.Idempotency,
	}

	r, isSharded := fnRunState.Client(ctx, v1id.AccountID, v1id.RunID)
	baseKey := fnRunState.kg.Idempotency(ctx, isSharded, v1id)

	return r, fmt.Sprintf("%s:finalize", baseKey)
}

func (v v2) Exists(ctx context.Context, id state.ID) (bool, error) {
	return v.mgr.Exists(ctx, id.Tenant.AccountID, id.RunID)
}

func (v v2) LoadDefers(ctx context.Context, id state.ID) (map[string]state.Defer, error) {
	return v.mgr.LoadDefers(ctx, id.Tenant.AccountID, id.FunctionID, id.RunID)
}

func (v v2) LoadDefersMeta(ctx context.Context, id state.ID) (map[string]state.DeferMeta, error) {
	return v.mgr.LoadDefersMeta(ctx, id.Tenant.AccountID, id.FunctionID, id.RunID)
}

// LoadEvents returns all events for a run.
func (v v2) LoadEvents(ctx context.Context, id state.ID) ([]json.RawMessage, error) {
	return v.mgr.LoadEvents(ctx, id.Tenant.AccountID, id.FunctionID, id.RunID)
}

// LoadSteps returns all steps for a run.
func (v v2) LoadSteps(ctx context.Context, id state.ID) (map[string]json.RawMessage, error) {
	return v.mgr.LoadSteps(ctx, id.Tenant.AccountID, id.FunctionID, id.RunID)
}

// LoadStepInputs returns only the step inputs for a run.
func (v v2) LoadStepInputs(ctx context.Context, id state.ID) (map[string]json.RawMessage, error) {
	return v.mgr.LoadStepInputs(ctx, id.Tenant.AccountID, id.FunctionID, id.RunID)
}

// LoadStepsWithIDs returns a list of steps with the given IDs for a run.
func (v v2) LoadStepsWithIDs(ctx context.Context, id state.ID, stepIDs []string) (map[string]json.RawMessage, error) {
	return v.mgr.LoadStepsWithIDs(ctx, id.Tenant.AccountID, id.FunctionID, id.RunID, stepIDs)
}

// LoadState returns all state for a run.
func (v v2) LoadState(ctx context.Context, id state.ID) (state.State, error) {
	var (
		err   error
		state = state.State{}
	)

	if state.Metadata, err = v.LoadMetadata(ctx, id); err != nil {
		return state, err
	}

	// Reassign id since state.Metadata.ID has more complete info. Specifically,
	// it has the function ID
	id = state.Metadata.ID

	if state.Events, err = v.LoadEvents(ctx, id); err != nil {
		return state, err
	}
	if state.Steps, err = v.LoadSteps(ctx, id); err != nil {
		return state, err
	}

	return state, nil
}

func (v v2) SaveDefer(ctx context.Context, id state.ID, d state.Defer) error {
	return v.mgr.SaveDefer(ctx, id.Tenant.AccountID, id.FunctionID, id.RunID, d)
}

func (v v2) SetDeferStatus(ctx context.Context, id state.ID, hashedID string, status enums.DeferStatus) error {
	return v.mgr.SetDeferStatus(ctx, id.Tenant.AccountID, id.FunctionID, id.RunID, hashedID, status)
}

func (v v2) SaveRejectedDefer(ctx context.Context, id state.ID, fnSlug string, hashedID string) error {
	return v.mgr.SaveRejectedDefer(ctx, id.Tenant.AccountID, id.FunctionID, id.RunID, fnSlug, hashedID)
}

// Metadata returns metadata for a given run
func (v v2) LoadMetadata(ctx context.Context, id state.ID, _ ...state.LoadMetadataOption) (state.Metadata, error) {
	md, err := v.mgr.metadata(ctx, id.Tenant.AccountID, id.RunID)
	if err != nil {
		return state.Metadata{}, err
	}

	stack, err := v.mgr.stack(ctx, id.Tenant.AccountID, id.RunID)
	if err != nil {
		return state.Metadata{}, err
	}

	var startedAt time.Time
	if md.StartedAt > 0 {
		startedAt = time.UnixMilli(md.StartedAt)
	}
	var scheduledAt time.Time
	if md.ScheduledAt > 0 {
		scheduledAt = time.UnixMilli(md.ScheduledAt)
	}

	result := state.Metadata{
		ID: state.ID{
			RunID:      md.Identifier.RunID,
			FunctionID: md.Identifier.WorkflowID,
			Tenant: state.Tenant{
				AppID:     md.Identifier.AppID,
				EnvID:     md.Identifier.WorkspaceID,
				AccountID: md.Identifier.AccountID,
			},
		},
		Config: *state.InitConfig(&state.Config{
			FunctionVersion:       md.Identifier.WorkflowVersion,
			SpanID:                md.SpanID,
			StartedAt:             startedAt,
			ScheduledAt:           scheduledAt,
			EventIDs:              md.Identifier.EventIDs,
			BatchID:               md.Identifier.BatchID,
			RequestVersion:        md.RequestVersion,
			Idempotency:           md.Identifier.Key,
			ReplayID:              md.Identifier.ReplayID,
			OriginalRunID:         md.Identifier.OriginalRunID,
			PriorityFactor:        md.Identifier.PriorityFactor,
			CustomConcurrencyKeys: md.Identifier.CustomConcurrencyKeys,
			Semaphores:            md.Identifier.Semaphores,
			SemaphoreOwner:        md.Identifier.SemaphoreOwner,
			Context:               md.Context,
			ForceStepPlan:         md.DisableImmediateExecution,
			HasAI:                 md.HasAI,
		}),
		Stack: stack,
		Metrics: state.RunMetrics{
			EventSize:          md.EventSize,
			StateSize:          md.StateSize,
			StepCount:          md.StepCount,
			MetadataSize:       md.MetadataSize,
			MetadataSizeLoaded: md.MetadataSize,
		},
	}

	// initialize function trace eagerly; this needs to unmarshal the trace carrier
	_ = result.Config.FunctionTrace()

	return result, nil
}

// LoadStack returns the current stack for a run.
func (v v2) LoadStack(ctx context.Context, id state.ID) ([]string, error) {
	return v.mgr.stack(ctx, id.Tenant.AccountID, id.RunID)
}

// LoadPending returns the set of pending step IDs for a run.
func (v v2) LoadPending(ctx context.Context, id state.ID) ([]string, error) {
	return v.mgr.loadPending(ctx, id.Tenant.AccountID, id.FunctionID, id.RunID)
}

// Update updates configuration on the state, eg. setting the execution
// version after communicating with the SDK.
func (v v2) UpdateMetadata(ctx context.Context, id state.ID, mutation state.MutableConfig) error {
	_, err := util.WithRetry(
		ctx,
		"state.UpdateMetadata",
		func(ctx context.Context) (bool, error) {
			err := v.mgr.UpdateMetadata(ctx, id.Tenant.AccountID, id.RunID, statev1.MetadataUpdate{
				DisableImmediateExecution: mutation.ForceStepPlan,
				RequestVersion:            mutation.RequestVersion,
				StartedAt:                 mutation.StartedAt,
				HasAI:                     mutation.HasAI,
			})

			return false, err
		},
		// a run that is gone stays gone, so a retry cannot succeed.
		v.retryPolicy(util.WithRetryConfRetryableErrors(func(err error) bool {
			return !errors.Is(err, statev1.ErrRunNotFound)
		})),
	)

	return err
}

// SaveStep saves step output for the given run ID and step ID.
func (v v2) SaveStep(ctx context.Context, id state.ID, stepID string, data []byte) (bool, error) {
	v1id := statev1.Identifier{
		RunID:      id.RunID,
		WorkflowID: id.FunctionID,
		AccountID:  id.Tenant.AccountID,
	}

	attempt := 0
	hasPending, err := util.WithRetry(
		ctx,
		"state.SaveStep",
		func(ctx context.Context) (bool, error) {
			attempt++
			return v.mgr.SaveResponse(ctx, v1id, stepID, string(data))
		},
		v.retryPolicy(
			util.WithRetryConfRetryableErrors(v.retryableError),
			util.WithRetryConfMaxBackoff(10*time.Second),
			util.WithRetryConfMaxAttempts(10),
		),
	)

	if errors.Is(err, statev1.ErrIdempotentResponse) {
		// This step data for this step ID has already been saved exactly as before.
		// NOTE: hasPending should be accurate in this case.
		if attempt > 1 {
			// Most likely our own first attempt landed despite the retry, same as
			// the duplicate case below, so this is a new save.
			logger.StdlibLogger(ctx).Warn(
				"swallowing idempotent step response",
				"attempt", attempt,
				"run_id", id.RunID,
				"step_id", util.SanitizeLogField(stepID),
			)
			return hasPending, nil
		}
		// Return the error so callers can tell an unchanged re-save (eg. an SDK
		// retrying a checkpoint) from a new one.
		return hasPending, err
	}

	if errors.Is(err, statev1.ErrDuplicateResponse) && attempt > 1 {
		// Swallow the error. Since the 2nd attempt has a "duplicate response"
		// (i.e. already exists in Redis), we can assume that the first attempt
		// successfully updated Redis despite the retry. This can happen if we
		// get a context timeout in Go code but Redis actually completed the
		// operation.
		logger.StdlibLogger(ctx).Warn(
			"swallowing duplicate response",
			"attempt", attempt,
			"run_id", id.RunID,
			"step_id", util.SanitizeLogField(stepID),
		)
		return false, nil
	}

	// We only record the number of bytes written after handling idempotent and
	// duplicate errors;  those don't count towards backing state store growth.
	metrics.IncrStateWrittenCounter(ctx, len(data), metrics.CounterOpt{
		PkgName: "redis_state",
		Tags: map[string]any{
			"account_id": id.Tenant.AccountID,
		},
	})
	metrics.HistogramStateWrittenCounter(ctx, int64(len(data)), metrics.HistogramOpt{
		PkgName: "redis_state",
	})

	return hasPending, err
}

func inboxIdentifier(id state.ID) statev1.Identifier {
	return statev1.Identifier{
		RunID:      id.RunID,
		WorkflowID: id.FunctionID,
		AccountID:  id.Tenant.AccountID,
	}
}

// SaveInboxMessage saves a message step of an inbox and returns the wait it satisfies.
func (v v2) SaveInboxMessage(ctx context.Context, id state.ID, msg state.InboxMessage) (*state.InboxWake, error) {
	return util.WithRetry(
		ctx,
		"state.SaveInboxMessage",
		func(ctx context.Context) (*state.InboxWake, error) {
			return v.mgr.SaveInboxMessage(ctx, inboxIdentifier(id), msg)
		},
		v.retryPolicy(util.WithRetryConfRetryableErrors(func(err error) bool {
			return v.retryableError(err) && !errors.Is(err, state.ErrRunNotFound)
		})),
	)
}

// RecordInboxWait records a wait and returns it if a saved message satisfies it.
func (v v2) RecordInboxWait(ctx context.Context, id state.ID, wait state.InboxWait) (*state.InboxWake, error) {
	return util.WithRetry(
		ctx,
		"state.RecordInboxWait",
		func(ctx context.Context) (*state.InboxWake, error) {
			return v.mgr.RecordInboxWait(ctx, inboxIdentifier(id), wait)
		},
		v.retryPolicy(),
	)
}

// TimeoutInboxWait times an inbox's wait out, if it is still recorded.
func (v v2) TimeoutInboxWait(ctx context.Context, id state.ID, inbox string, waitID string, data []byte) (*state.InboxWake, error) {
	return util.WithRetry(
		ctx,
		"state.TimeoutInboxWait",
		func(ctx context.Context) (*state.InboxWake, error) {
			return v.mgr.TimeoutInboxWait(ctx, inboxIdentifier(id), inbox, waitID, data)
		},
		v.retryPolicy(),
	)
}

// CloseInbox saves a close and ends the inbox's wait.
func (v v2) CloseInbox(ctx context.Context, id state.ID, closing state.InboxClose) (*state.InboxWake, bool, error) {
	type closed struct {
		wake    *state.InboxWake
		pending bool
	}

	out, err := util.WithRetry(
		ctx,
		"state.CloseInbox",
		func(ctx context.Context) (closed, error) {
			wake, pending, err := v.mgr.CloseInbox(ctx, inboxIdentifier(id), closing)

			return closed{wake: wake, pending: pending}, err
		},
		v.retryPolicy(),
	)

	return out.wake, out.pending, err
}

// DeleteInboxWait removes the inbox's wait if it is the wait waitID.
func (v v2) DeleteInboxWait(ctx context.Context, id state.ID, inbox string, waitID string) error {
	_, err := util.WithRetry(
		ctx,
		"state.DeleteInboxWait",
		func(ctx context.Context) (bool, error) {
			return false, v.mgr.DeleteInboxWait(ctx, inboxIdentifier(id), inbox, waitID)
		},
		v.retryPolicy(),
	)

	return err
}

// LoadInboxWaits returns the waits recorded for a run, and the inboxes that
// were closed.
func (v v2) LoadInboxWaits(ctx context.Context, id state.ID) (state.InboxWaitSet, error) {
	return util.WithRetry(
		ctx,
		"state.LoadInboxWaits",
		func(ctx context.Context) (state.InboxWaitSet, error) {
			return v.mgr.LoadInboxWaits(ctx, inboxIdentifier(id))
		},
		v.retryPolicy(),
	)
}

// SavePending saves pending step IDs for the given run ID.
func (v v2) SavePending(ctx context.Context, id state.ID, pending []string) error {
	v1id := statev1.Identifier{
		RunID:      id.RunID,
		WorkflowID: id.FunctionID,
		AccountID:  id.Tenant.AccountID,
	}

	_, err := util.WithRetry(
		ctx,
		"state.SavePending",
		func(ctx context.Context) (bool, error) {
			err := v.mgr.SavePending(ctx, v1id, pending)
			return false, err
		},
		v.retryPolicy(),
	)

	return err
}

// ConsumePause consumes a pause by its ID such that it can't be used again.
func (v v2) ConsumePause(ctx context.Context, p statev1.Pause, opts statev1.ConsumePauseOpts) (statev1.ConsumePauseResult, error) {
	r, err := util.WithRetry(
		ctx,
		"state.ConsumePause",
		func(ctx context.Context) (statev1.ConsumePauseResult, error) {
			res, err := v.mgr.ConsumePause(ctx, p, opts)
			return res, err
		},
		v.retryPolicy(),
	)

	return r, err
}

// IncrementMetadataSize atomically increments the cumulative metadata size
// counter for a run via HINCRBY.
func (v v2) IncrementMetadataSize(ctx context.Context, id state.ID, delta int) error {
	return v.mgr.IncrementMetadataSize(ctx, id.Tenant.AccountID, id.RunID, delta)
}

func (v v2) retryPolicy(opts ...util.RetryConfSetting) util.RetryConf {
	if v.disabledRetries {
		opts = append(opts, util.WithRetryConfMaxAttempts(1))
	}
	return util.NewRetryConf(opts...)
}

// determine what errors are retriable
func (v v2) retryableError(err error) bool {
	switch {
	case errors.Is(err, statev1.ErrIdempotentResponse):
		return false
	case errors.Is(err, statev1.ErrDuplicateResponse):
		return false
	case errors.Is(err, state.ErrInboxStepsFull), errors.Is(err, state.ErrInboxStateFull), errors.Is(err, state.ErrInboxClosed):
		return false
	case errors.Is(err, statev1.ErrRunNotFound):
		// the run is deleted, so a retry gets the same result.
		return false
	}

	return true
}
