package apiv1

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/api/apiv1/apiv1auth"
	"github.com/inngest/inngest/pkg/cqrs"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/publicerr"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
	"github.com/inngest/inngest/pkg/tracing"
	"github.com/inngest/inngest/pkg/tracing/meta"
	"github.com/inngest/inngest/pkg/tracing/metadata"
	"github.com/inngest/inngest/pkg/util"
	"github.com/oklog/ulid/v2"
)

// deterministicSpanIDCutoff is the earliest run-creation time for which the
// deterministic span ID scheme is guaranteed to be in use. Runs created before
// this point are served by the legacy ClickHouse query path.
var deterministicSpanIDCutoff = time.Date(2026, time.June, 10, 21, 29, 25, 0, time.UTC)

type MetadataOpts struct {
	Flag AllowMetadataFlag

	SpanExtractor metadata.SpanExtractor
}

type AllowMetadataFlag func(ctx context.Context, accountID uuid.UUID) bool

func (am AllowMetadataFlag) Enabled(ctx context.Context, accountID uuid.UUID) bool {
	if am == nil {
		return false
	}

	return am(ctx, accountID)
}

func (a router) addRunMetadata(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	auth, err := a.opts.AuthFinder(ctx)
	if err != nil {
		_ = publicerr.WriteHTTP(w, publicerr.Wrap(err, 401, "No auth found"))
		return
	}

	if !a.opts.MetadataOpts.Flag.Enabled(ctx, auth.AccountID()) {
		_ = publicerr.WriteHTTP(w, publicerr.Errorf(403, "Metadata is not enabled for this account"))
		return
	}

	runID, err := ulid.Parse(chi.URLParam(r, "runID"))
	if err != nil {
		_ = publicerr.WriteHTTP(w, publicerr.Wrapf(err, 400, "Invalid run ID: %s", chi.URLParam(r, "runID")))
		return
	}

	data := AddRunMetadataRequest{}
	if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
		_ = publicerr.WriteHTTP(w, publicerr.Wrap(err, 400, "Invalid metadata target"))
		return
	}

	if data.Target.StepID == nil {
		switch {
		case data.Target.StepIndex != nil:
			err = errors.New("target.step_id must be defined if target.step_index is defined")
		case data.Target.StepAttempt != nil:
			err = errors.New("target.step_id must be defined if target.step_attempt is defined")
		case data.Target.SpanID != nil:
			err = errors.New("target.step_id must be defined if target.span_id is defined")
		}
	}

	if err != nil {
		_ = publicerr.WriteHTTP(w, publicerr.Wrap(err, 400, "Invalid metadata target"))
		return
	}

	err = a.AddRunMetadata(ctx, auth, runID, &data)
	switch {
	case errors.Is(err, metadata.ErrMetadataSpanTooLarge):
		_ = publicerr.WriteHTTP(w, publicerr.Wrap(err, 413, "Metadata span exceeds maximum size of 64KB"))
		return
	case errors.Is(err, metadata.ErrRunMetadataSizeExceeded):
		_ = publicerr.WriteHTTP(w, publicerr.Wrap(err, 413, "Cumulative metadata size exceeds limit"))
		return
	case err != nil:
		_ = publicerr.WriteHTTP(w, err)
		return
	}

}

type RunMetadataTarget struct {
	StepID *string `json:"step_id"`
	// StepIndex == nil is equivalent to StepIndex == 0
	StepIndex *int `json:"step_index"`
	// When StepAttempt == -1 (legacy) or nil, select the last attempt
	StepAttempt *int    `json:"step_attempt"`
	SpanID      *string `json:"span_id"`
}

// hashedStepID returns the internal hashed step ID (meta.Attrs.StepID) for
// the target's userland StepID and StepIndex. StepID must be non-nil.
func (t *RunMetadataTarget) hashedStepID() string {
	if t.StepIndex == nil || *t.StepIndex == 0 {
		sum := sha1.Sum([]byte(*t.StepID))
		return hex.EncodeToString(sum[:])
	}
	sum := sha1.Sum(fmt.Appendf(nil, "%s:%d", *t.StepID, *t.StepIndex))
	return hex.EncodeToString(sum[:])
}

// addStepIdentity adds the target's step identity to a metadata span's attrs
// so OnMetadataEntry listeners can attribute it to a step (see
// tracing.buildSyncMetadataEntry). No-op for run-scoped targets.
func (t *RunMetadataTarget) addStepIdentity(attrs *meta.SerializableAttrs) {
	if t.StepID == nil {
		return
	}
	hashed := t.hashedStepID()
	meta.AddAttr(attrs, meta.Attrs.StepID, &hashed)
	meta.AddAttr(attrs, meta.Attrs.StepUserlandID, t.StepID)
	if t.StepIndex != nil {
		meta.AddAttr(attrs, meta.Attrs.StepUserlandIndex, t.StepIndex)
	}
	// A nil or negative attempt means "latest attempt", which isn't known
	// without a span lookup.
	if t.StepAttempt != nil && *t.StepAttempt >= 0 {
		meta.AddAttr(attrs, meta.Attrs.StepAttempt, t.StepAttempt)
	}
}

type AddRunMetadataRequest struct {
	Target   RunMetadataTarget `json:"target"`
	Metadata []metadata.Update `json:"metadata"`
}

type AddRunMetadataOpts struct {
	State                  statev2.RunService
	TracerProvider         tracing.TracerProvider
	TraceReader            cqrs.TraceReader
	SyncLifecycleListeners []execution.SyncLifecycleListener
}

func AddRunMetadata(ctx context.Context, opts AddRunMetadataOpts, auth apiv1auth.V1Auth, runID ulid.ULID, req *AddRunMetadataRequest) error {
	tracerProvider := opts.TracerProvider
	if tracerProvider == nil {
		tracerProvider = tracing.NewNoopTracerProvider()
	}
	r := router{
		API: &API{
			opts: Opts{
				State:                  opts.State,
				TracerProvider:         tracerProvider,
				TraceReader:            opts.TraceReader,
				SyncLifecycleListeners: opts.SyncLifecycleListeners,
			},
		},
	}
	return r.AddRunMetadata(ctx, auth, runID, req)
}

func (a router) AddRunMetadata(ctx context.Context, auth apiv1auth.V1Auth, runID ulid.ULID, req *AddRunMetadataRequest) error {
	if err := metadata.ValidateUpdatesAllowed(req.Metadata); err != nil {
		return publicerr.Wrap(err, 400, "Invalid metadata")
	}

	// Runs created before the deterministic span ID scheme was deployed use
	// the legacy ClickHouse query path to locate the parent span.
	if ulid.Time(runID.Time()).Before(deterministicSpanIDCutoff) {
		return a.addRunMetadataLegacy(ctx, auth, runID, req)
	}

	// Load run metadata from the state store. The lookup uses only AccountID
	// and RunID; FunctionID and AppID are populated from the stored state.
	// The state store is immediately consistent, so no retry is needed here.
	partialID := statev2.ID{
		RunID: runID,
		Tenant: statev2.Tenant{
			EnvID:     auth.WorkspaceID(),
			AccountID: auth.AccountID(),
		},
	}

	var stateMetadata *statev2.Metadata
	loadedFromState := false
	if a.opts.State != nil {
		md, err := a.opts.State.LoadMetadata(ctx, partialID)
		if errors.Is(err, statev2.ErrRunNotFound) || errors.Is(err, statev2.ErrMetadataNotFound) {
			logger.StdlibLogger(ctx).Warn("failed to load run metadata for size limit check, falling back to request-local limit",
				"error", err,
				"run_id", runID.String(),
			)
		} else if err != nil {
			return publicerr.Wrap(err, 500, "Unable to load run metadata")
		} else {
			stateMetadata = &md
			loadedFromState = true
		}
	}

	// Missing state uses a request-local fallback so this write still enforces
	// the cumulative size limit within the request.
	if stateMetadata == nil {
		stateMetadata = &statev2.Metadata{ID: partialID}
	}
	statev2.InitConfig(&stateMetadata.Config)

	// Build the parent span reference and determine scope. For run-scoped and
	// step-scoped metadata the span reference is computed deterministically from
	// the run/step IDs, removing any dependency on ClickHouse. The
	// extended-trace case still looks up the user-created span by its ID.
	var parentSpanRef *meta.SpanReference
	var scope metadata.Scope

	switch {
	case req.Target.StepID == nil:
		scope = enums.MetadataScopeRun
		parentSpanRef = tracing.RunSpanRefFromMetadata(stateMetadata)

	case req.Target.StepAttempt == nil || req.Target.SpanID == nil:
		scope = enums.MetadataScopeStep

		hashedStepID := req.Target.hashedStepID()

		if req.Target.StepAttempt == nil || *req.Target.StepAttempt < 0 {
			parentSpanRef = tracing.FinalizedStepSpanRefFromMetadataAndStepID(stateMetadata, hashedStepID)
		} else {
			parentSpanRef = tracing.RetryStepSpanRefFromMetadataAndStepID(stateMetadata, hashedStepID, *req.Target.StepAttempt)
		}

	default:
		scope = enums.MetadataScopeExtendedTrace
		// The TraceID is the same for all spans in the run and is derived
		// deterministically from the runID. The span itself is referenced by
		// the caller-supplied SpanID, so no ClickHouse lookup is needed.
		traceID := tracing.DeterministicSpanConfig(runID[:]).TraceID.String()
		spanID := *req.Target.SpanID
		parentSpanRef = &meta.SpanReference{
			TraceParent:            fmt.Sprintf("00-%s-%s-00", traceID, spanID),
			DynamicSpanID:          spanID,
			DynamicSpanTraceParent: fmt.Sprintf("00-%s-%s-00", traceID, spanID),
		}
	}

	addTenantIDs := func(cfg *tracing.MetadataSpanConfig) {
		meta.AddAttr(cfg.Attrs, meta.Attrs.AccountID, new(auth.AccountID()))
		meta.AddAttr(cfg.Attrs, meta.Attrs.EnvID, new(auth.WorkspaceID()))
		meta.AddAttr(cfg.Attrs, meta.Attrs.FunctionID, &stateMetadata.ID.FunctionID)
		meta.AddAttr(cfg.Attrs, meta.Attrs.RunID, &stateMetadata.ID.RunID)
		meta.AddAttr(cfg.Attrs, meta.Attrs.AppID, &stateMetadata.ID.Tenant.AppID)
		req.Target.addStepIdentity(cfg.Attrs)
	}
	spanOpts := []tracing.MetadataSpanAttrOpts{addTenantIDs}
	// The request-local fallback only carries partialID (no FunctionID or
	// AppID), so only dispatch to sync listeners once the full identity was
	// loaded from state.
	if loadedFromState {
		spanOpts = append(spanOpts, tracing.WithMetadataSyncListeners(a.opts.SyncLifecycleListeners...))
	}

	// Persist the cumulative size delta even when a write below fails: spans
	// created before the failure (IE the first keys of a split legacy update)
	// still count toward the run's quota. Only persist when we loaded from
	// state, the fallback Metadata is request-local w/ no backing store.
	if loadedFromState {
		defer a.persistMetadataSizeDelta(ctx, stateMetadata, runID)
	}

	for _, md := range req.Metadata {
		_, err := tracing.CreateMetadataSpan(
			ctx,
			a.opts.TracerProvider,
			parentSpanRef,
			"router.AddRunMetadata",
			pkgName,
			stateMetadata,
			md,
			scope,
			spanOpts...,
		)
		if err != nil {
			return err
		}
	}
	if parentSpanRef != nil && parentSpanRef.DynamicSpanID != "" {
		if err := a.opts.TracerProvider.UpdateSpan(ctx, &tracing.UpdateSpanOptions{
			Debug:      &tracing.SpanDebugData{Location: "router.AddRunMetadata.refreshTarget"},
			Metadata:   stateMetadata,
			TargetSpan: parentSpanRef,
		}); err != nil {
			return err
		}
	}

	return nil
}

// addRunMetadataLegacy is the original implementation for runs created before
// deterministicSpanIDCutoff. It queries ClickHouse to locate the parent span
// with a retry loop to absorb Kafka→ClickHouse propagation latency.
func (a router) addRunMetadataLegacy(ctx context.Context, auth apiv1auth.V1Auth, runID ulid.ULID, req *AddRunMetadataRequest) error {
	if a.opts.TraceReader == nil {
		return publicerr.Errorf(http.StatusBadRequest, "trace reader not provided, aborting legacy metadata retrieval")
	}

	var parentSpan *cqrs.OtelSpan
	var scope metadata.Scope
	var err error
	var attempts int
	start := time.Now()

	// This retry only exists because of eventual consistency in ClickHouse
	// data. There's a race condition where the parent span may not be queryable
	// when the metadata update arrives.
	//
	// There's also a related race where a successful retry span isn't queryable
	// yet, which causes us to mistakenly update metadata on a prior failed
	// attempt.
	//
	// The retry config is sized so that the cumulative backoff covers roughly
	// one minute, which gives the Kafka→ClickHouse pipeline time to land the
	// span.
	_, err = util.WithRetry(
		ctx,
		"apiv1.AddRunMetadata.getParentSpan",
		func(ctx context.Context) (any, error) {
			attempts++
			parentSpan, scope, err = a.getParentSpan(ctx, auth, runID, &req.Target)
			return nil, err
		},
		// 2s → 4s → 8s → 15s → 15s → 15s
		util.NewRetryConf(
			util.WithRetryConfMaxAttempts(7),
			util.WithRetryConfInitialBackoff(2*time.Second),
			util.WithRetryConfMaxBackoff(15*time.Second),
		),
	)
	if err != nil {
		logger.StdlibLogger(ctx).Error(
			"failed to get parent span for metadata",
			"error", err,
			"attempts", attempts,
			"run_id", runID,
			"target", req.Target,
		)
		return err
	}
	metrics.HistogramMetadataGetParentSpanDuration(
		ctx,
		time.Since(start),
		attempts,
		metrics.HistogramOpt{
			PkgName: pkgName,
		},
	)

	// Load run metadata to enforce the per-run cumulative size limit against
	// metadata that already exists in the run, not just this request.
	stateID := statev2.ID{
		RunID:      parentSpan.RunID,
		FunctionID: parentSpan.FunctionID,
		Tenant: statev2.Tenant{
			AppID:     parentSpan.AppID,
			EnvID:     auth.WorkspaceID(),
			AccountID: auth.AccountID(),
		},
	}

	var stateMetadata *statev2.Metadata
	loadedFromState := false
	if a.opts.State != nil {
		md, err := a.opts.State.LoadMetadata(ctx, stateID)
		if errors.Is(err, statev2.ErrRunNotFound) || errors.Is(err, statev2.ErrMetadataNotFound) {
			logger.StdlibLogger(ctx).Warn("failed to load run metadata for size limit check, falling back to request-local limit",
				"error", err,
				"run_id", runID.String(),
			)
		} else if err != nil {
			return publicerr.Wrap(err, 500, "Unable to load run metadata")
		} else {
			stateMetadata = &md
			loadedFromState = true
		}
	}

	// Missing state uses a request-local fallback so this write still enforces
	// the cumulative size limit within the request.
	if stateMetadata == nil {
		stateMetadata = &statev2.Metadata{ID: stateID}
	}
	statev2.InitConfig(&stateMetadata.Config)

	parentSpanRef := &meta.SpanReference{
		TraceParent:            fmt.Sprintf("00-%s-%s-00", parentSpan.TraceID, parentSpan.SpanID),
		DynamicSpanID:          parentSpan.SpanID,
		DynamicSpanTraceParent: fmt.Sprintf("00-%s-%s-00", parentSpan.TraceID, parentSpan.SpanID),
	}

	addTenantIDs := func(cfg *tracing.MetadataSpanConfig) {
		meta.AddAttr(cfg.Attrs, meta.Attrs.AccountID, new(auth.AccountID()))
		meta.AddAttr(cfg.Attrs, meta.Attrs.EnvID, new(auth.WorkspaceID()))
		meta.AddAttr(cfg.Attrs, meta.Attrs.FunctionID, &parentSpan.FunctionID)
		meta.AddAttr(cfg.Attrs, meta.Attrs.RunID, &parentSpan.RunID)
		meta.AddAttr(cfg.Attrs, meta.Attrs.AppID, &parentSpan.AppID)
		req.Target.addStepIdentity(cfg.Attrs)
		// Prefer the step identity resolved from the parent span, which
		// pins the concrete attempt when the request asked for the latest.
		if req.Target.StepID != nil && parentSpan.Attributes != nil {
			pa := parentSpan.Attributes
			if pa.StepID != nil {
				meta.AddAttr(cfg.Attrs, meta.Attrs.StepID, pa.StepID)
			}
			if pa.StepUserlandID != nil {
				meta.AddAttr(cfg.Attrs, meta.Attrs.StepUserlandID, pa.StepUserlandID)
			}
			if pa.StepUserlandIndex != nil {
				meta.AddAttr(cfg.Attrs, meta.Attrs.StepUserlandIndex, pa.StepUserlandIndex)
			}
			if pa.StepAttempt != nil {
				meta.AddAttr(cfg.Attrs, meta.Attrs.StepAttempt, pa.StepAttempt)
			}
		}
	}

	// See AddRunMetadata, persist the size delta even on a partial failure.
	if loadedFromState {
		defer a.persistMetadataSizeDelta(ctx, stateMetadata, runID)
	}

	for _, md := range req.Metadata {
		_, err = tracing.CreateMetadataSpan(
			ctx,
			a.opts.TracerProvider,
			parentSpanRef,
			"router.AddRunMetadata",
			pkgName,
			stateMetadata,
			md,
			scope,
			addTenantIDs,
			tracing.WithMetadataSyncListeners(a.opts.SyncLifecycleListeners...),
		)
		if err != nil {
			return err
		}
	}
	if parentSpanRef != nil && parentSpanRef.DynamicSpanID != "" {
		if err := a.opts.TracerProvider.UpdateSpan(ctx, &tracing.UpdateSpanOptions{
			Debug:      &tracing.SpanDebugData{Location: "router.AddRunMetadata.refreshTarget"},
			Metadata:   stateMetadata,
			TargetSpan: parentSpanRef,
		}); err != nil {
			return err
		}
	}

	return nil
}

// persistMetadataSizeDelta writes the cumulative metadata size delta
// accumulated on md back to the state store. Errors are logged, not returned:
// the metadata spans are already written.
func (a router) persistMetadataSizeDelta(ctx context.Context, md *statev2.Metadata, runID ulid.ULID) {
	delta := md.Metrics.SwapMetadataSizeDelta()
	if delta <= 0 {
		return
	}
	if err := statev2.TryIncrementMetadataSize(ctx, a.opts.State, md.ID, delta); err != nil {
		logger.StdlibLogger(ctx).Error("failed to persist metadata size delta",
			"error", err,
			"run_id", runID.String(),
			"delta", delta,
		)
	}
}

func (a router) getParentSpan(ctx context.Context, auth apiv1auth.V1Auth, runID ulid.ULID, target *RunMetadataTarget) (*cqrs.OtelSpan, metadata.Scope, error) {
	var scope metadata.Scope
	var span *cqrs.OtelSpan
	var err error

	switch {
	case target.StepID == nil:
		scope = enums.MetadataScopeRun
		span, err = a.opts.TraceReader.GetRunSpanByRunID(ctx, runID, auth.AccountID(), auth.WorkspaceID())
	case target.StepAttempt == nil || target.SpanID == nil:
		stepID := target.hashedStepID()

		if target.StepAttempt == nil || *target.StepAttempt < 0 {
			scope = enums.MetadataScopeStep
			span, err = a.opts.TraceReader.GetLatestExecutionSpanByStepID(ctx, runID, stepID, auth.AccountID(), auth.WorkspaceID())
		} else {
			scope = enums.MetadataScopeStep
			span, err = a.opts.TraceReader.GetExecutionSpanByStepIDAndAttempt(ctx, runID, stepID, *target.StepAttempt, auth.AccountID(), auth.WorkspaceID())
		}
	default:
		scope = enums.MetadataScopeExtendedTrace
		// TODO: require that this is a extended trace span
		span, err = a.opts.TraceReader.GetSpanBySpanID(ctx, runID, *target.SpanID, auth.AccountID(), auth.WorkspaceID())
	}

	switch {
	case err != nil:
		return nil, 0, publicerr.Wrap(err, 404, "Unable to find metadata target")
	case span == nil:
		// Cloud's GetRunSpanByRunID implementation can return `(nil, nil)`
		return nil, 0, publicerr.Errorf(404, "Unable to find metadata target")
	}

	return span, scope, nil
}
