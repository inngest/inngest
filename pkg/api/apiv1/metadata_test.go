package apiv1

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/api/apiv1/apiv1auth"
	"github.com/inngest/inngest/pkg/cqrs"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/publicerr"
	"github.com/inngest/inngest/pkg/tracing"
	"github.com/inngest/inngest/pkg/tracing/meta"
	"github.com/inngest/inngest/pkg/tracing/metadata"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// metadataTraceReader stubs the trace reader for legacy-path tests.
type metadataTraceReader struct {
	cqrs.TraceReader
	span *cqrs.OtelSpan
}

func (r metadataTraceReader) GetRunSpanByRunID(context.Context, ulid.ULID, uuid.UUID, uuid.UUID) (*cqrs.OtelSpan, error) {
	return r.span, nil
}

func (r metadataTraceReader) GetLatestExecutionSpanByStepID(context.Context, ulid.ULID, string, uuid.UUID, uuid.UUID) (*cqrs.OtelSpan, error) {
	return r.span, nil
}

type metadataTracerProvider struct {
	t       *testing.T
	wantID  statev2.ID
	called  bool
	updated []*tracing.UpdateSpanOptions
	written []writtenMetadata
}

// writtenMetadata is the kind, op & values of a created metadata span.
type writtenMetadata struct {
	Kind   metadata.Kind
	Op     metadata.Opcode
	Values metadata.Values
}

type metadataStateLoader struct {
	statev2.RunService
	loadMetadata func(context.Context, statev2.ID) (statev2.Metadata, error)
}

func (s metadataStateLoader) LoadMetadata(ctx context.Context, id statev2.ID, _ ...statev2.LoadMetadataOption) (statev2.Metadata, error) {
	if s.loadMetadata != nil {
		return s.loadMetadata(ctx, id)
	}
	return statev2.Metadata{}, errors.New("unexpected LoadMetadata call")
}

func (p *metadataTracerProvider) CreateSpan(_ context.Context, _ string, opts *tracing.CreateSpanOptions) (*meta.SpanReference, error) {
	p.called = true

	require.NotNil(p.t, opts.Metadata)
	require.Equal(p.t, p.wantID, opts.Metadata.ID)
	require.NotPanics(p.t, func() {
		_ = opts.Metadata.Config.DebugRunID()
		_ = opts.Metadata.Config.DebugSessionID()
	})

	kind, _ := meta.GetAttr(opts.Attributes, meta.Attrs.MetadataKind)
	op, _ := meta.GetAttr(opts.Attributes, meta.Attrs.MetadataOp)
	values, _ := meta.GetAttr(opts.Attributes, meta.Attrs.Metadata)
	require.NotNil(p.t, kind)
	require.NotNil(p.t, op)
	require.NotNil(p.t, values)
	p.written = append(p.written, writtenMetadata{Kind: *kind, Op: *op, Values: *values})

	return &meta.SpanReference{}, nil
}

func (p *metadataTracerProvider) CreateDroppableSpan(context.Context, string, *tracing.CreateSpanOptions) (*tracing.DroppableSpan, error) {
	return nil, errors.New("unexpected CreateDroppableSpan call")
}

func (p *metadataTracerProvider) UpdateSpan(_ context.Context, opts *tracing.UpdateSpanOptions) error {
	p.updated = append(p.updated, opts)
	return nil
}

// ForceFlush satisfies the TracerProvider interface. No batched spans in
// this in-memory test fixture.
func (p *metadataTracerProvider) ForceFlush(_ context.Context) error {
	return nil
}

// Shutdown satisfies the TracerProvider interface. No underlying resources
// to release for this in-memory test fixture.
func (p *metadataTracerProvider) Shutdown(_ context.Context) error {
	return nil
}

// newRunID returns a ULID with the current time (new path).
func newRunID() ulid.ULID {
	return ulid.Make()
}

// preDeterministicSpanIDRunID returns a ULID timestamped before deterministicSpanIDCutoff (legacy path).
func preDeterministicSpanIDRunID() ulid.ULID {
	ts := ulid.Timestamp(deterministicSpanIDCutoff.Add(-time.Hour))
	return ulid.MustNew(ts, rand.New(rand.NewSource(0)))
}

// TestAddRunMetadataNewPathUsesStateForTenantIDs verifies that on the new path
// the FunctionID and AppID attached to the metadata span come from the state
// store, not from a ClickHouse span query.
func TestAddRunMetadataNewPathUsesStateForTenantIDs(t *testing.T) {
	ctx := t.Context()
	auth, err := apiv1auth.NilAuthFinder(ctx)
	require.NoError(t, err)

	runID := newRunID()
	functionID := uuid.New()
	appID := uuid.New()
	wantID := statev2.ID{
		RunID:      runID,
		FunctionID: functionID,
		Tenant: statev2.Tenant{
			AppID:     appID,
			EnvID:     auth.WorkspaceID(),
			AccountID: auth.AccountID(),
		},
	}

	tp := &metadataTracerProvider{t: t, wantID: wantID}
	r := router{API: &API{opts: Opts{
		State: metadataStateLoader{loadMetadata: func(_ context.Context, _ statev2.ID) (statev2.Metadata, error) {
			return statev2.Metadata{ID: wantID}, nil
		}},
		TracerProvider: tp,
	}}}

	err = r.AddRunMetadata(ctx, auth, runID, &AddRunMetadataRequest{
		Metadata: []metadata.Update{{RawUpdate: metadata.RawUpdate{
			Kind:   "userland.scores",
			Op:     enums.MetadataOpcodeMerge,
			Values: metadata.Values{"score": json.RawMessage(`{"value":1}`)},
		}}},
	})
	require.NoError(t, err)
	require.True(t, tp.called)
	require.Len(t, tp.updated, 1)
	require.NotNil(t, tp.updated[0].TargetSpan)
}

// TestAddRunMetadataNewPathFallbackToPartialIDWhenStateMissing verifies that
// when the state store has no record for the run, the metadata span is still
// created using the partial ID (zero FunctionID/AppID).
func TestAddRunMetadataNewPathFallbackToPartialIDWhenStateMissing(t *testing.T) {
	ctx := t.Context()
	auth, err := apiv1auth.NilAuthFinder(ctx)
	require.NoError(t, err)

	runID := newRunID()
	wantID := statev2.ID{
		RunID: runID,
		Tenant: statev2.Tenant{
			EnvID:     auth.WorkspaceID(),
			AccountID: auth.AccountID(),
		},
	}

	tp := &metadataTracerProvider{t: t, wantID: wantID}
	r := router{API: &API{opts: Opts{
		State: metadataStateLoader{loadMetadata: func(context.Context, statev2.ID) (statev2.Metadata, error) {
			return statev2.Metadata{}, statev2.ErrMetadataNotFound
		}},
		TracerProvider: tp,
	}}}

	err = r.AddRunMetadata(ctx, auth, runID, &AddRunMetadataRequest{
		Metadata: []metadata.Update{{RawUpdate: metadata.RawUpdate{
			Kind:   "userland.scores",
			Op:     enums.MetadataOpcodeMerge,
			Values: metadata.Values{"score": json.RawMessage(`{"value":1}`)},
		}}},
	})
	require.NoError(t, err)
	require.True(t, tp.called)
	require.Len(t, tp.updated, 1)
	require.NotNil(t, tp.updated[0].TargetSpan)
}

func TestAddRunMetadataReturnsTransientStateLoadError(t *testing.T) {
	ctx := t.Context()
	auth, err := apiv1auth.NilAuthFinder(ctx)
	require.NoError(t, err)

	runID := newRunID()
	loadErr := errors.New("temporary state load failure")
	tp := &metadataTracerProvider{t: t}
	r := router{API: &API{opts: Opts{
		TracerProvider: tp,
		State: metadataStateLoader{loadMetadata: func(context.Context, statev2.ID) (statev2.Metadata, error) {
			return statev2.Metadata{}, loadErr
		}},
	}}}

	err = r.AddRunMetadata(ctx, auth, runID, &AddRunMetadataRequest{
		Metadata: []metadata.Update{{RawUpdate: metadata.RawUpdate{
			Kind:   "userland.scores",
			Op:     enums.MetadataOpcodeMerge,
			Values: metadata.Values{"score": json.RawMessage(`{"value":1}`)},
		}}},
	})
	require.ErrorIs(t, err, loadErr)
	var publicErr publicerr.Error
	require.ErrorAs(t, err, &publicErr)
	require.Equal(t, 500, publicErr.Status)
	require.Equal(t, "Unable to load run metadata", publicErr.Message)
	require.False(t, tp.called)
}

func TestAddRunMetadataAllowsScoreMetadata(t *testing.T) {
	ctx := t.Context()
	auth, err := apiv1auth.NilAuthFinder(ctx)
	require.NoError(t, err)

	runID := newRunID()
	functionID := uuid.New()
	appID := uuid.New()
	stepID := "score-step"
	wantID := statev2.ID{
		RunID:      runID,
		FunctionID: functionID,
		Tenant: statev2.Tenant{
			AppID:     appID,
			EnvID:     auth.WorkspaceID(),
			AccountID: auth.AccountID(),
		},
	}

	tp := &metadataTracerProvider{t: t, wantID: wantID}
	r := router{API: &API{opts: Opts{
		State: metadataStateLoader{loadMetadata: func(_ context.Context, _ statev2.ID) (statev2.Metadata, error) {
			return statev2.Metadata{ID: wantID}, nil
		}},
		TracerProvider: tp,
	}}}

	err = r.AddRunMetadata(ctx, auth, runID, &AddRunMetadataRequest{
		Target: RunMetadataTarget{StepID: &stepID},
		Metadata: []metadata.Update{{RawUpdate: metadata.RawUpdate{
			Kind:   metadata.KindInngestScore,
			Op:     enums.MetadataOpcodeMerge,
			Values: metadata.Values{"passed": json.RawMessage(`{"value": true}`)},
		}}},
	})
	require.NoError(t, err)
	require.True(t, tp.called)
}

func TestAddRunMetadataRejectsInvalidScoreMetadata(t *testing.T) {
	ctx := t.Context()
	auth, err := apiv1auth.NilAuthFinder(ctx)
	require.NoError(t, err)

	runID := newRunID()
	r := router{API: &API{opts: Opts{
		State: metadataStateLoader{loadMetadata: func(context.Context, statev2.ID) (statev2.Metadata, error) {
			require.Fail(t, "LoadMetadata should not be called for invalid metadata")
			return statev2.Metadata{}, nil
		}},
	}}}

	err = r.AddRunMetadata(ctx, auth, runID, &AddRunMetadataRequest{
		Metadata: []metadata.Update{{RawUpdate: metadata.RawUpdate{
			Kind:   metadata.KindInngestScore,
			Op:     enums.MetadataOpcodeMerge,
			Values: metadata.Values{"score": json.RawMessage(`{"value": {"nested":1}}`)},
		}}},
	})
	require.ErrorIs(t, err, metadata.ErrScoreValueInvalid)
}

func TestAddRunMetadataAllowsRunScopedScoreMetadata(t *testing.T) {
	ctx := t.Context()
	auth, err := apiv1auth.NilAuthFinder(ctx)
	require.NoError(t, err)

	runID := newRunID()
	functionID := uuid.New()
	appID := uuid.New()
	wantID := statev2.ID{
		RunID:      runID,
		FunctionID: functionID,
		Tenant: statev2.Tenant{
			AppID:     appID,
			EnvID:     auth.WorkspaceID(),
			AccountID: auth.AccountID(),
		},
	}

	tp := &metadataTracerProvider{t: t, wantID: wantID}
	r := router{API: &API{opts: Opts{
		State: metadataStateLoader{loadMetadata: func(_ context.Context, _ statev2.ID) (statev2.Metadata, error) {
			return statev2.Metadata{ID: wantID}, nil
		}},
		TracerProvider: tp,
	}}}

	err = r.AddRunMetadata(ctx, auth, runID, &AddRunMetadataRequest{
		Metadata: []metadata.Update{{RawUpdate: metadata.RawUpdate{
			Kind:   metadata.KindInngestScore,
			Op:     enums.MetadataOpcodeMerge,
			Values: metadata.Values{"accuracy": json.RawMessage(`{"value": 1}`)},
		}}},
	})
	require.NoError(t, err)
	require.True(t, tp.called)
}

func TestAddRunMetadataRejectsDisallowedInngestKind(t *testing.T) {
	ctx := t.Context()
	auth, err := apiv1auth.NilAuthFinder(ctx)
	require.NoError(t, err)

	runID := newRunID()
	r := router{API: &API{opts: Opts{}}}

	err = r.AddRunMetadata(ctx, auth, runID, &AddRunMetadataRequest{
		Metadata: []metadata.Update{{RawUpdate: metadata.RawUpdate{
			Kind:   "inngest.internal",
			Op:     enums.MetadataOpcodeMerge,
			Values: metadata.Values{"score": json.RawMessage(`1`)},
		}}},
	})
	require.ErrorIs(t, err, metadata.ErrKindNotAllowed)
}

// TestAddRunMetadataLegacyPathForOldRuns verifies that run IDs created before
// deterministicSpanIDCutoff are routed through the legacy ClickHouse query
// path (getParentSpan with retry).
func TestAddRunMetadataLegacyPathForOldRuns(t *testing.T) {
	ctx := t.Context()
	auth, err := apiv1auth.NilAuthFinder(ctx)
	require.NoError(t, err)

	runID := preDeterministicSpanIDRunID()
	functionID := uuid.New()
	appID := uuid.New()
	wantID := statev2.ID{
		RunID:      runID,
		FunctionID: functionID,
		Tenant: statev2.Tenant{
			AppID:     appID,
			EnvID:     auth.WorkspaceID(),
			AccountID: auth.AccountID(),
		},
	}

	tp := &metadataTracerProvider{t: t, wantID: wantID}
	r := router{API: &API{opts: Opts{
		TraceReader: metadataTraceReader{span: &cqrs.OtelSpan{
			RawOtelSpan: cqrs.RawOtelSpan{
				TraceID: "00000000000000000000000000000001",
				SpanID:  "0000000000000001",
			},
			RunID:      runID,
			FunctionID: functionID,
			AppID:      appID,
		}},
		TracerProvider: tp,
	}}}

	err = r.AddRunMetadata(ctx, auth, runID, &AddRunMetadataRequest{
		Metadata: []metadata.Update{{RawUpdate: metadata.RawUpdate{
			Kind:   "userland.scores",
			Op:     enums.MetadataOpcodeMerge,
			Values: metadata.Values{"score": json.RawMessage(`{"value":1}`)},
		}}},
	})
	require.NoError(t, err)
	require.True(t, tp.called)
}

// metadataEntryRecorder records OnMetadataEntry dispatches.
type metadataEntryRecorder struct {
	execution.NoopSyncLifecycleListener
	entries []execution.MetadataEntry
}

func (r *metadataEntryRecorder) OnMetadataEntry(_ context.Context, entry execution.MetadataEntry) {
	r.entries = append(r.entries, entry)
}

func scoreUpdate() []metadata.Update {
	return []metadata.Update{{RawUpdate: metadata.RawUpdate{
		Kind:   "userland.scores",
		Op:     enums.MetadataOpcodeMerge,
		Values: metadata.Values{"score": json.RawMessage(`{"value":1}`)},
	}}}
}

func TestAddRunMetadataNewPathSyncEntryCarriesStepIdentity(t *testing.T) {
	ctx := t.Context()
	auth, err := apiv1auth.NilAuthFinder(ctx)
	require.NoError(t, err)

	runID := newRunID()
	wantID := statev2.ID{
		RunID:      runID,
		FunctionID: uuid.New(),
		Tenant: statev2.Tenant{
			AppID:     uuid.New(),
			EnvID:     auth.WorkspaceID(),
			AccountID: auth.AccountID(),
		},
	}

	rec := &metadataEntryRecorder{}
	r := router{API: &API{opts: Opts{
		State: metadataStateLoader{loadMetadata: func(context.Context, statev2.ID) (statev2.Metadata, error) {
			return statev2.Metadata{ID: wantID}, nil
		}},
		TracerProvider:         &metadataTracerProvider{t: t, wantID: wantID},
		SyncLifecycleListeners: []execution.SyncLifecycleListener{rec},
	}}}

	stepID, index, attempt := "my-step", 2, 1
	target := RunMetadataTarget{StepID: &stepID, StepIndex: &index, StepAttempt: &attempt}
	err = r.AddRunMetadata(ctx, auth, runID, &AddRunMetadataRequest{Target: target, Metadata: scoreUpdate()})
	require.NoError(t, err)

	require.Len(t, rec.entries, 1)
	entry := rec.entries[0]
	require.Equal(t, wantID.FunctionID, entry.FunctionID)
	require.Equal(t, wantID.Tenant.AppID, entry.AppID)
	require.Equal(t, stepID, entry.StepID)
	require.Equal(t, target.hashedStepID(), entry.StepHashedID)
	require.Equal(t, &index, entry.StepIndex)
	require.Equal(t, &attempt, entry.StepAttempt)
}

// TestAddRunMetadataNewPathFallbackSkipsSyncDispatch verifies the
// request-local fallback (zero FunctionID/AppID) never reaches listeners.
func TestAddRunMetadataNewPathFallbackSkipsSyncDispatch(t *testing.T) {
	ctx := t.Context()
	auth, err := apiv1auth.NilAuthFinder(ctx)
	require.NoError(t, err)

	runID := newRunID()
	wantID := statev2.ID{
		RunID: runID,
		Tenant: statev2.Tenant{
			EnvID:     auth.WorkspaceID(),
			AccountID: auth.AccountID(),
		},
	}

	rec := &metadataEntryRecorder{}
	tp := &metadataTracerProvider{t: t, wantID: wantID}
	r := router{API: &API{opts: Opts{
		State: metadataStateLoader{loadMetadata: func(context.Context, statev2.ID) (statev2.Metadata, error) {
			return statev2.Metadata{}, statev2.ErrRunNotFound
		}},
		TracerProvider:         tp,
		SyncLifecycleListeners: []execution.SyncLifecycleListener{rec},
	}}}

	err = r.AddRunMetadata(ctx, auth, runID, &AddRunMetadataRequest{Metadata: scoreUpdate()})
	require.NoError(t, err)
	require.True(t, tp.called)
	require.Empty(t, rec.entries)
}

// TestAddRunMetadataLegacyPathSyncEntryUsesResolvedStepIdentity verifies the
// legacy path reports the parent span's resolved attempt when the request
// targets the latest attempt.
func TestAddRunMetadataLegacyPathSyncEntryUsesResolvedStepIdentity(t *testing.T) {
	ctx := t.Context()
	auth, err := apiv1auth.NilAuthFinder(ctx)
	require.NoError(t, err)

	runID := preDeterministicSpanIDRunID()
	functionID := uuid.New()
	appID := uuid.New()
	wantID := statev2.ID{
		RunID:      runID,
		FunctionID: functionID,
		Tenant: statev2.Tenant{
			AppID:     appID,
			EnvID:     auth.WorkspaceID(),
			AccountID: auth.AccountID(),
		},
	}

	stepID := "my-step"
	target := RunMetadataTarget{StepID: &stepID}
	hashed := target.hashedStepID()
	resolvedAttempt := 3

	rec := &metadataEntryRecorder{}
	r := router{API: &API{opts: Opts{
		TraceReader: metadataTraceReader{span: &cqrs.OtelSpan{
			RawOtelSpan: cqrs.RawOtelSpan{
				TraceID: "00000000000000000000000000000001",
				SpanID:  "0000000000000001",
			},
			Attributes: &meta.ExtractedValues{
				StepID:         &hashed,
				StepUserlandID: &stepID,
				StepAttempt:    &resolvedAttempt,
			},
			RunID:      runID,
			FunctionID: functionID,
			AppID:      appID,
		}},
		TracerProvider:         &metadataTracerProvider{t: t, wantID: wantID},
		SyncLifecycleListeners: []execution.SyncLifecycleListener{rec},
	}}}

	err = r.AddRunMetadata(ctx, auth, runID, &AddRunMetadataRequest{Target: target, Metadata: scoreUpdate()})
	require.NoError(t, err)

	require.Len(t, rec.entries, 1)
	entry := rec.entries[0]
	require.Equal(t, functionID, entry.FunctionID)
	require.Equal(t, stepID, entry.StepID)
	require.Equal(t, hashed, entry.StepHashedID)
	require.Nil(t, entry.StepIndex)
	require.Equal(t, &resolvedAttempt, entry.StepAttempt)
}

func TestAddRunMetadataLegacyPathRequiresTraceReader(t *testing.T) {
	ctx := t.Context()
	auth, err := apiv1auth.NilAuthFinder(ctx)
	require.NoError(t, err)

	runID := preDeterministicSpanIDRunID()
	r := router{API: &API{opts: Opts{}}}

	require.NotPanics(t, func() {
		err = r.AddRunMetadata(ctx, auth, runID, &AddRunMetadataRequest{
			Metadata: []metadata.Update{{RawUpdate: metadata.RawUpdate{
				Kind:   "userland.scores",
				Op:     enums.MetadataOpcodeMerge,
				Values: metadata.Values{"score": json.RawMessage(`{"value":1}`)},
			}}},
		})
	})

	var publicErr publicerr.Error
	require.ErrorAs(t, err, &publicErr)
	require.Equal(t, http.StatusBadRequest, publicErr.Status)
	require.Equal(t, "trace reader not provided, aborting legacy metadata retrieval", publicErr.Message)
}

// TestAddRunMetadataHTTPSplitsLegacyScores posts the legacy score shape older
// SDKs send (several names under inngest.score w/ op merge) and checks it 200s
// & gets written as one set per score name.
func TestAddRunMetadataHTTPSplitsLegacyScores(t *testing.T) {
	ctx := t.Context()
	auth, err := apiv1auth.NilAuthFinder(ctx)
	require.NoError(t, err)

	runID := newRunID()
	wantID := statev2.ID{
		RunID:      runID,
		FunctionID: uuid.New(),
		Tenant: statev2.Tenant{
			AppID:     uuid.New(),
			EnvID:     auth.WorkspaceID(),
			AccountID: auth.AccountID(),
		},
	}

	tp := &metadataTracerProvider{t: t, wantID: wantID}
	r := router{API: &API{opts: Opts{
		AuthFinder: apiv1auth.NilAuthFinder,
		MetadataOpts: MetadataOpts{
			Flag: func(context.Context, uuid.UUID) bool { return true },
		},
		State: metadataStateLoader{loadMetadata: func(context.Context, statev2.ID) (statev2.Metadata, error) {
			return statev2.Metadata{ID: wantID}, nil
		}},
		TracerProvider: tp,
	}}}

	body := `{
		"target": {"run_id": "` + runID.String() + `"},
		"metadata": [{
			"kind": "inngest.score",
			"op": "merge",
			"values": {"accuracy": {"value": 0.95}, "passed": {"value": true}}
		}]
	}`
	req := httptest.NewRequest(http.MethodPost, "/runs/"+runID.String()+"/metadata", strings.NewReader(body))
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("runID", runID.String())
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	w := httptest.NewRecorder()

	r.addRunMetadata(w, req)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, []writtenMetadata{
		{Kind: "inngest.score.accuracy", Op: enums.MetadataOpcodeSet, Values: metadata.Values{"value": json.RawMessage(`0.95`)}},
		{Kind: "inngest.score.passed", Op: enums.MetadataOpcodeSet, Values: metadata.Values{"value": json.RawMessage(`true`)}},
	}, tp.written)
}

// failingMetadataTracerProvider fails the failOn'th CreateSpan call.
type failingMetadataTracerProvider struct {
	*metadataTracerProvider
	failOn int
	calls  int
}

func (p *failingMetadataTracerProvider) CreateSpan(ctx context.Context, name string, opts *tracing.CreateSpanOptions) (*meta.SpanReference, error) {
	p.calls++
	if p.calls == p.failOn {
		return nil, errors.New("create span failed")
	}
	return p.metadataTracerProvider.CreateSpan(ctx, name, opts)
}

// sizeRecordingState records persisted metadata size deltas.
type sizeRecordingState struct {
	metadataStateLoader
	deltas []int
}

func (s *sizeRecordingState) IncrementMetadataSize(_ context.Context, _ statev2.ID, delta int) error {
	s.deltas = append(s.deltas, delta)
	return nil
}

// TestAddRunMetadataPersistsSizeOfPartialSplitWrite verifies that when a
// legacy score update is split and a later split span fails, the size of the
// spans already written is still persisted to the state store.
func TestAddRunMetadataPersistsSizeOfPartialSplitWrite(t *testing.T) {
	ctx := t.Context()
	auth, err := apiv1auth.NilAuthFinder(ctx)
	require.NoError(t, err)

	runID := newRunID()
	wantID := statev2.ID{
		RunID:      runID,
		FunctionID: uuid.New(),
		Tenant: statev2.Tenant{
			AppID:     uuid.New(),
			EnvID:     auth.WorkspaceID(),
			AccountID: auth.AccountID(),
		},
	}

	tp := &failingMetadataTracerProvider{
		metadataTracerProvider: &metadataTracerProvider{t: t, wantID: wantID},
		failOn:                 2,
	}
	state := &sizeRecordingState{metadataStateLoader: metadataStateLoader{
		loadMetadata: func(_ context.Context, _ statev2.ID) (statev2.Metadata, error) {
			return statev2.Metadata{ID: wantID}, nil
		},
	}}
	r := router{API: &API{opts: Opts{State: state, TracerProvider: tp}}}

	// Legacy score shape w/ 2 names, split into 2 spans in key order: "a"
	// is written, "b" fails.
	err = r.AddRunMetadata(ctx, auth, runID, &AddRunMetadataRequest{
		Metadata: []metadata.Update{{RawUpdate: metadata.RawUpdate{
			Kind: metadata.KindInngestScore,
			Op:   enums.MetadataOpcodeMerge,
			Values: metadata.Values{
				"a": json.RawMessage(`{"value":1}`),
				"b": json.RawMessage(`{"value":2}`),
			},
		}}},
	})
	require.Error(t, err)

	require.Len(t, tp.written, 1)
	require.Equal(t, metadata.ScoreKind("a"), tp.written[0].Kind)

	written := metadata.Values{"value": json.RawMessage(`1`)}.Size()
	require.Equal(t, []int{written}, state.deltas)
}
