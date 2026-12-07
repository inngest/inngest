package statestoretest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution/state"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/oklog/ulid/v2"
)

// ServiceFactory constructs a fresh v2.RunService wired to clock, rng, and an
// optional PauseDeleteRecorder for conformance and differential testing.
type ServiceFactory func(t *testing.T, clock *sim.SimClock, rng *sim.Rand, pd PauseDeleteRecorder) statev2.RunService

type recordedPauseDelete struct {
	runID       ulid.ULID
	workspaceID uuid.UUID
}

type mockPauseDeleter struct {
	mu    sync.Mutex
	calls []recordedPauseDelete
}

func (m *mockPauseDeleter) DeletePausesForRun(_ context.Context, runID ulid.ULID, workspaceID uuid.UUID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, recordedPauseDelete{runID: runID, workspaceID: workspaceID})
	return nil
}

func (m *mockPauseDeleter) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.calls)
}

// ConformanceOption configures RunConformance.
type ConformanceOption func(*conformanceConfig)

type conformanceConfig struct {
	redisCompatMode       bool
	noopFinalizationClaim bool
	runOnlyEngine         bool
}

// WithRedisCompatMode skips conformance assertions that expose known legacy
// multi-key redis_state bugs (such as Delete only tombstoning the post-Migrate
// metadata key so Create resurrects a deleted run). Leave unset for Oracle and
// our custom state store engine.
func WithRedisCompatMode() ConformanceOption {
	return func(c *conformanceConfig) {
		c.redisCompatMode = true
	}
}

// WithNoopFinalizationClaim configures RunConformance for backends whose
// ClaimFinalization is an at-least-once no-op (always returning Claimed=true
// with a no-op Release) rather than an exclusive distributed lease.
func WithNoopFinalizationClaim() ConformanceOption {
	return func(c *conformanceConfig) {
		c.noopFinalizationClaim = true
	}
}

// WithRunOnlyEngine configures RunConformance for a standalone Run engine
// without a dedicated IdemShard (dedup is RunID-scoped via RunIndex tombstones;
// cross-RunID explicit idempotency keys and LookupIdempotency live on
// ShardKindIdem).
func WithRunOnlyEngine() ConformanceOption {
	return func(c *conformanceConfig) {
		c.runOnlyEngine = true
	}
}

// RunConformance executes the full deterministic v2.RunService conformance
// suite (covering all production parity edge cases) against any backend.
func RunConformance(t *testing.T, newSvc ServiceFactory, opts ...ConformanceOption) {
	t.Helper()
	var cfg conformanceConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	t.Run("MissingRunAsymmetricErrors", func(t *testing.T) {
		clock := sim.NewSimClock(time.Time{})
		rng := sim.NewRand(101)
		svc := newSvc(t, clock, rng, nil)
		ctx := context.Background()
		id := makeRunID(rng, clock)

		if ok, err := svc.Exists(ctx, id); err != nil || ok {
			t.Fatalf("Exists(missing) = (%v, %v), want (false, nil)", ok, err)
		}
		if _, err := svc.LoadMetadata(ctx, id); !statev2.IsRunNotFound(err) {
			t.Fatalf("LoadMetadata(missing) err = %v, want ErrRunNotFound", err)
		}
		if _, err := svc.LoadState(ctx, id); !statev2.IsRunNotFound(err) {
			t.Fatalf("LoadState(missing) err = %v, want ErrRunNotFound", err)
		}
		if _, err := svc.LoadEvents(ctx, id); !errors.Is(err, state.ErrEventNotFound) {
			t.Fatalf("LoadEvents(missing) err = %v, want ErrEventNotFound", err)
		}
		if steps, err := svc.LoadSteps(ctx, id); err != nil || len(steps) != 0 {
			t.Fatalf("LoadSteps(missing) = (%v, %v), want (empty, nil)", steps, err)
		}
		if inputs, err := svc.LoadStepInputs(ctx, id); err != nil || len(inputs) != 0 {
			t.Fatalf("LoadStepInputs(missing) = (%v, %v), want (empty, nil)", inputs, err)
		}
		if byID, err := svc.LoadStepsWithIDs(ctx, id, []string{"s1"}); err != nil || len(byID) != 0 {
			t.Fatalf("LoadStepsWithIDs(missing) = (%v, %v), want (empty, nil)", byID, err)
		}
		if stack, err := svc.LoadStack(ctx, id); err != nil || len(stack) != 0 {
			t.Fatalf("LoadStack(missing) = (%v, %v), want (empty, nil)", stack, err)
		}
		if pend, err := svc.LoadPending(ctx, id); err != nil || len(pend) != 0 {
			t.Fatalf("LoadPending(missing) = (%v, %v), want (empty, nil)", pend, err)
		}
		if defers, err := svc.LoadDefers(ctx, id); err != nil || len(defers) != 0 {
			t.Fatalf("LoadDefers(missing) = (%v, %v), want (empty, nil)", defers, err)
		}
		if dm, err := svc.LoadDefersMeta(ctx, id); err != nil || len(dm) != 0 {
			t.Fatalf("LoadDefersMeta(missing) = (%v, %v), want (empty, nil)", dm, err)
		}
		if iw, err := svc.LoadInboxWaits(ctx, id); err != nil || len(iw.Waits) != 0 || len(iw.Closed) != 0 {
			t.Fatalf("LoadInboxWaits(missing) = (%+v, %v), want (empty, nil)", iw, err)
		}
		if err := svc.UpdateMetadata(ctx, id, statev2.MutableConfig{HasAI: true}); !statev2.IsRunNotFound(err) {
			t.Fatalf("UpdateMetadata(missing) err = %v, want ErrRunNotFound", err)
		}
		if _, err := svc.SaveStep(ctx, id, "s1", []byte(`{"data":1}`)); !statev2.IsRunNotFound(err) {
			t.Fatalf("SaveStep(missing) err = %v, want ErrRunNotFound", err)
		}
		if err := svc.Delete(ctx, id); err != nil {
			t.Fatalf("Delete(missing) err = %v, want nil", err)
		}
	})

	t.Run("CreateStepsInputsAndNoResurrection", func(t *testing.T) {
		clock := sim.NewSimClock(time.Time{})
		rng := sim.NewRand(102)
		pd := &mockPauseDeleter{}
		svc := newSvc(t, clock, rng, pd)
		ctx := context.Background()
		id := makeRunID(rng, clock)

		cs := statev2.CreateState{
			Metadata: statev2.Metadata{
				ID: id,
				Config: *statev2.InitConfig(&statev2.Config{
					FunctionVersion: 1,
					RequestVersion:  consts.RequestVersionUnknown,
					ScheduledAt:     clock.Now(),
					Idempotency:     "idem-k1",
				}),
			},
			Events: []json.RawMessage{json.RawMessage(`{"name":"test/evt"}`)},
			Steps: []state.MemoizedStep{
				{ID: "pre-1", Data: map[string]any{"data": "ok"}},
			},
			StepInputs: []state.MemoizedStep{
				{ID: "in-1", Data: map[string]any{"x": 42}},
			},
		}
		st, err := svc.Create(ctx, cs)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if st.Metadata.Metrics.StepCount != 1 {
			t.Fatalf("StepCount = %d, want 1 (StepInputs must not increment StepCount)", st.Metadata.Metrics.StepCount)
		}
		stack, err := svc.LoadStack(ctx, id)
		if err != nil {
			t.Fatalf("LoadStack: %v", err)
		}
		if len(stack) != 1 || stack[0] != "pre-1" {
			t.Fatalf("LoadStack = %v, want [pre-1]", stack)
		}
		// LoadSteps merges StepInputs wrapped as {"input":...}, while LoadStepsWithIDs omits StepInputs.
		allSteps, err := svc.LoadSteps(ctx, id)
		if err != nil {
			t.Fatalf("LoadSteps: %v", err)
		}
		if string(allSteps["in-1"]) != `{"input":{"x":42}}` {
			t.Fatalf("LoadSteps[in-1] = %s, want wrapped input", allSteps["in-1"])
		}
		byID, err := svc.LoadStepsWithIDs(ctx, id, []string{"pre-1", "in-1"})
		if err != nil {
			t.Fatalf("LoadStepsWithIDs: %v", err)
		}
		if _, hasIn := byID["in-1"]; hasIn {
			t.Fatalf("LoadStepsWithIDs must not include StepInputs")
		}
		if _, hasPre := byID["pre-1"]; !hasPre {
			t.Fatalf("LoadStepsWithIDs missing pre-1")
		}

		// Overwriting step in-1 with output replaces wrapped input in LoadSteps.
		if err := svc.SavePending(ctx, id, []string{"in-1", "p-2"}); err != nil {
			t.Fatalf("SavePending: %v", err)
		}
		// SavePending replaces, does not append.
		if err := svc.SavePending(ctx, id, []string{"in-1", "p-3"}); err != nil {
			t.Fatalf("SavePending replace: %v", err)
		}
		pend, _ := svc.LoadPending(ctx, id)
		sort.Strings(pend)
		if len(pend) != 2 || pend[0] != "in-1" || pend[1] != "p-3" {
			t.Fatalf("LoadPending = %v, want [in-1 p-3]", pend)
		}

		outData := []byte(`{"data":"done"}`)
		hasPend, err := svc.SaveStep(ctx, id, "in-1", outData)
		if err != nil || !hasPend {
			t.Fatalf("SaveStep(in-1) = (%v, %v), want (true, nil)", hasPend, err)
		}
		// Idempotent exact match must return accurate hasPending (true) + ErrIdempotentResponse.
		hasPend, err = svc.SaveStep(ctx, id, "in-1", outData)
		if !errors.Is(err, statev2.ErrIdempotentResponse) || !hasPend {
			t.Fatalf("SaveStep idempotent = (%v, %v), want (true, ErrIdempotentResponse)", hasPend, err)
		}
		// Idempotent exact match MUST NOT remove stepID from Pending if it was re-added!
		if err := svc.SavePending(ctx, id, []string{"in-1"}); err != nil {
			t.Fatalf("SavePending re-add in-1: %v", err)
		}
		hasPend, err = svc.SaveStep(ctx, id, "in-1", outData)
		if !errors.Is(err, statev2.ErrIdempotentResponse) || !hasPend {
			t.Fatalf("SaveStep idempotent with re-added pending = (%v, %v), want (true, ErrIdempotentResponse)", hasPend, err)
		}
		pendAfterIdem, err := svc.LoadPending(ctx, id)
		if err != nil || len(pendAfterIdem) != 1 || pendAfterIdem[0] != "in-1" {
			t.Fatalf("SaveStep idempotent mutated pending: got %v (err=%v), want [in-1]", pendAfterIdem, err)
		}
		// Different bytes -> ErrDuplicateResponse.
		hasPend, err = svc.SaveStep(ctx, id, "in-1", []byte(`{"data":"diff"}`))
		if !errors.Is(err, statev2.ErrDuplicateResponse) || hasPend {
			t.Fatalf("SaveStep duplicate = (%v, %v), want (false, ErrDuplicateResponse)", hasPend, err)
		}

		// UpdateMetadata: StartedAt write-once, HasAI monotonic, ForceStepPlan & RequestVersion LWW.
		t1 := clock.Now()
		if err := svc.UpdateMetadata(ctx, id, statev2.MutableConfig{
			StartedAt:      t1,
			RequestVersion: 2,
			ForceStepPlan:  true,
			HasAI:          true,
		}); err != nil {
			t.Fatalf("UpdateMetadata 1: %v", err)
		}
		clock.Advance(5 * time.Second)
		if err := svc.UpdateMetadata(ctx, id, statev2.MutableConfig{
			StartedAt:      clock.Now(),
			RequestVersion: 3,
			ForceStepPlan:  false,
			HasAI:          false,
		}); err != nil {
			t.Fatalf("UpdateMetadata 2: %v", err)
		}
		md, err := svc.LoadMetadata(ctx, id)
		if err != nil {
			t.Fatalf("LoadMetadata: %v", err)
		}
		if !md.Config.StartedAt.Equal(truncateMS(t1)) {
			t.Fatalf("StartedAt = %v, want write-once %v", md.Config.StartedAt, truncateMS(t1))
		}
		if !md.Config.HasAI {
			t.Fatalf("HasAI reverted to false; must be monotonic")
		}
		if md.Config.RequestVersion != 3 || md.Config.ForceStepPlan {
			t.Fatalf("LWW fields wrong: rv=%d fsp=%v", md.Config.RequestVersion, md.Config.ForceStepPlan)
		}

		// Duplicate Create with same idempotency key returns original RunID + ErrIdentifierExists.
		if !cfg.runOnlyEngine {
			dupID := makeRunID(rng, clock)
			dupID.FunctionID = id.FunctionID
			dupID.Tenant = id.Tenant
			csDup := cs
			csDup.Metadata.ID = dupID
			dupState, err := svc.Create(ctx, csDup)
			if !errors.Is(err, state.ErrIdentifierExists) || dupState.Metadata.ID.RunID != id.RunID {
				t.Fatalf("Create dup = (%v, %v), want (origRunID=%v, ErrIdentifierExists)", dupState.Metadata.ID.RunID, err, id.RunID)
			}

			// Delete with WithIsMigration skips PauseDeleter; normal Delete invokes it.
			if err := svc.Delete(ctx, id, statev2.WithIsMigration()); err != nil {
				t.Fatalf("Delete(WithIsMigration): %v", err)
			}
			if pd.count() != 0 {
				t.Fatalf("Delete(WithIsMigration) called PauseDeleter %d times, want 0", pd.count())
			}
			// Post-delete: idempotency key is tombstoned & returns original RunID + ErrIdentifierTombstone
			// with initialized Config (EventID() must not panic).
			tombState, err := svc.Create(ctx, csDup)
			if !errors.Is(err, state.ErrIdentifierTombstone) || tombState.Metadata.ID.RunID != id.RunID {
				t.Fatalf("Create after Delete = (%v, %v), want (origRunID=%v, ErrIdentifierTombstone)", tombState.Metadata.ID.RunID, err, id.RunID)
			}
			_ = tombState.Metadata.Config.EventID()
		} else {
			// Standalone Run engine deduplicates by RunID (live + RunIndex tombstone).
			dupState, err := svc.Create(ctx, cs)
			if !errors.Is(err, state.ErrIdentifierExists) || dupState.Metadata.ID.RunID != id.RunID {
				t.Fatalf("Create dup same RunID = (%v, %v), want (origRunID=%v, ErrIdentifierExists)", dupState.Metadata.ID.RunID, err, id.RunID)
			}
			if err := svc.Delete(ctx, id, statev2.WithIsMigration()); err != nil {
				t.Fatalf("Delete(WithIsMigration): %v", err)
			}
			if pd.count() != 0 {
				t.Fatalf("Delete(WithIsMigration) called PauseDeleter %d times, want 0", pd.count())
			}
			tombState, err := svc.Create(ctx, cs)
			if !errors.Is(err, state.ErrIdentifierTombstone) || tombState.Metadata.ID.RunID != id.RunID {
				t.Fatalf("Create same RunID after Delete = (%v, %v), want (origRunID=%v, ErrIdentifierTombstone)", tombState.Metadata.ID.RunID, err, id.RunID)
			}
			_ = tombState.Metadata.Config.EventID()
		}
		// No resurrection on late SaveStep / UpdateMetadata.
		if _, err := svc.SaveStep(ctx, id, "late", []byte(`{}`)); !statev2.IsRunNotFound(err) {
			t.Fatalf("late SaveStep err = %v, want ErrRunNotFound", err)
		}
		if err := svc.UpdateMetadata(ctx, id, statev2.MutableConfig{HasAI: true}); !statev2.IsRunNotFound(err) {
			t.Fatalf("late UpdateMetadata err = %v, want ErrRunNotFound", err)
		}
		if ok, _ := svc.Exists(ctx, id); ok {
			t.Fatalf("run resurrected after Delete")
		}

		// Empty Idempotency == "" must also tombstone for 24h after Delete while
		// LookupIdempotency(..., "") still returns (nil, nil).
		emptyID := makeRunID(rng, clock)
		evtID := rng.NewULID(uint64(clock.NowMS()))
		csEmpty := basicCreateState(emptyID, clock)
		csEmpty.Metadata.Config.EventIDs = []ulid.ULID{evtID}
		if _, err := svc.Create(ctx, csEmpty); err != nil {
			t.Fatalf("Create(empty idem): %v", err)
		}
		if ent, err := svc.LookupIdempotency(ctx, emptyID, ""); err != nil || ent != nil {
			t.Fatalf("LookupIdempotency(empty) = (%+v, %v), want (nil, nil)", ent, err)
		}
		if err := svc.Delete(ctx, emptyID, statev2.WithIsMigration()); err != nil {
			t.Fatalf("Delete(empty idem): %v", err)
		}
		tombEmpty, err := svc.Create(ctx, csEmpty)
		if !errors.Is(err, state.ErrIdentifierTombstone) || tombEmpty.Metadata.ID.RunID != emptyID.RunID {
			t.Fatalf("Create(empty idem after Delete) = (%v, %v), want (origRunID=%v, ErrIdentifierTombstone)", tombEmpty.Metadata.ID.RunID, err, emptyID.RunID)
		}
		_ = tombEmpty.Metadata.Config.EventID()
		clock.Advance(consts.FunctionIdempotencyPeriod + time.Second)
		if _, err := svc.Create(ctx, csEmpty); err != nil {
			t.Fatalf("Create(empty idem after 24h TTL): %v", err)
		}
	})

	t.Run("ConsumePauseEdgeCases", func(t *testing.T) {
		clock := sim.NewSimClock(time.Time{})
		rng := sim.NewRand(103)
		svc := newSvc(t, clock, rng, nil)
		ctx := context.Background()
		id := makeRunID(rng, clock)

		// Empty DataKey is a no-op even on missing run.
		res, err := svc.ConsumePause(ctx, state.Pause{
			Identifier: state.PauseIdentifier{RunID: id.RunID, FunctionID: id.FunctionID, AccountID: id.Tenant.AccountID},
			WorkspaceID: id.Tenant.EnvID,
			DataKey:     "",
		}, state.ConsumePauseOpts{Data: nil})
		if err != nil || !res.DidConsume {
			t.Fatalf("ConsumePause(empty DataKey) = (%+v, %v), want (DidConsume=true, nil)", res, err)
		}

		_, err = svc.Create(ctx, basicCreateState(id, clock))
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		_ = svc.SavePending(ctx, id, []string{"p-nil", "other"})
		pause := state.Pause{
			Identifier:  state.PauseIdentifier{RunID: id.RunID, FunctionID: id.FunctionID, AccountID: id.Tenant.AccountID},
			WorkspaceID: id.Tenant.EnvID,
			DataKey:     "p-nil",
		}
		// Nil data MUST write "null" and push onto Stack.
		res, err = svc.ConsumePause(ctx, pause, state.ConsumePauseOpts{Data: nil})
		if err != nil || !res.DidConsume || !res.HasPendingSteps {
			t.Fatalf("ConsumePause(nil) = (%+v, %v), want DidConsume=true HasPending=true", res, err)
		}
		// Idempotent retry must preserve HasPendingSteps = true.
		res, err = svc.ConsumePause(ctx, pause, state.ConsumePauseOpts{Data: nil})
		if err != nil || !res.DidConsume || !res.HasPendingSteps {
			t.Fatalf("ConsumePause(nil retry) = (%+v, %v), want DidConsume=true HasPending=true", res, err)
		}
		// Duplicate with different data returns DidConsume=false, err=nil.
		res, err = svc.ConsumePause(ctx, pause, state.ConsumePauseOpts{Data: map[string]int{"a": 1}})
		if err != nil || res.DidConsume {
			t.Fatalf("ConsumePause(diff data) = (%+v, %v), want DidConsume=false, nil", res, err)
		}
		steps, _ := svc.LoadSteps(ctx, id)
		if string(steps["p-nil"]) != "null" {
			t.Fatalf("steps[p-nil] = %q, want \"null\"", steps["p-nil"])
		}
	})

	t.Run("DefersLimitsAbortAndSentinel", func(t *testing.T) {
		clock := sim.NewSimClock(time.Time{})
		rng := sim.NewRand(104)
		svc := newSvc(t, clock, rng, nil)
		ctx := context.Background()
		id := makeRunID(rng, clock)
		if _, err := svc.Create(ctx, basicCreateState(id, clock)); err != nil {
			t.Fatalf("Create: %v", err)
		}

		// Fill 3 MiB input with Meta; exceeding 4 MiB writes Rejected sentinel.
		bigInput := bytes.Repeat([]byte("a"), 3*1024*1024)
		bigInput[0], bigInput[len(bigInput)-1] = '"', '"'
		err := svc.SaveDefer(ctx, id, statev2.Defer{
			FnSlug:         "app-fn",
			HashedID:       "d1",
			ScheduleStatus: enums.DeferStatusAfterRun,
			Input:          bigInput,
			Meta:           json.RawMessage(`{"trace":"t1"}`),
		})
		if err != nil {
			t.Fatalf("SaveDefer d1: %v", err)
		}
		overInput := bytes.Repeat([]byte("b"), 2*1024*1024)
		overInput[0], overInput[len(overInput)-1] = '"', '"'
		err = svc.SaveDefer(ctx, id, statev2.Defer{
			FnSlug:         "app-fn",
			HashedID:       "d2-over",
			ScheduleStatus: enums.DeferStatusAfterRun,
			Input:          overInput,
		})
		if !errors.Is(err, statev2.ErrDeferInputAggregateExceeded) {
			t.Fatalf("SaveDefer d2-over err = %v, want ErrDeferInputAggregateExceeded", err)
		}
		// Sentinel must exist as Rejected, and retransmit of d2-over must no-op (dup check first).
		defers, _ := svc.LoadDefers(ctx, id)
		if defers["d2-over"].ScheduleStatus != enums.DeferStatusRejected {
			t.Fatalf("d2-over status = %v, want Rejected sentinel", defers["d2-over"].ScheduleStatus)
		}
		if err := svc.SaveDefer(ctx, id, statev2.Defer{
			FnSlug: "app-fn", HashedID: "d2-over", ScheduleStatus: enums.DeferStatusAfterRun, Input: json.RawMessage(`"ok"`),
		}); err != nil {
			t.Fatalf("retransmit of rejected defer err = %v, want nil", err)
		}

		// Aborting d1 frees its 3 MiB Input budget while preserving Meta.
		if err := svc.SetDeferStatus(ctx, id, "d1", enums.DeferStatusAborted); err != nil {
			t.Fatalf("SetDeferStatus Aborted: %v", err)
		}
		dm, _ := svc.LoadDefersMeta(ctx, id)
		if string(dm["d1"].Meta) != `{"trace":"t1"}` {
			t.Fatalf("Abort cleared Meta: got %s", dm["d1"].Meta)
		}
		// Now 2 MiB fits!
		if err := svc.SaveDefer(ctx, id, statev2.Defer{
			FnSlug: "app-fn", HashedID: "d3", ScheduleStatus: enums.DeferStatusAfterRun, Input: overInput,
		}); err != nil {
			t.Fatalf("SaveDefer d3 after abort freed budget: %v", err)
		}
		// Missing hashedID errors.
		if err := svc.SetDeferStatus(ctx, id, "nonexistent", enums.DeferStatusScheduled); err == nil {
			t.Fatalf("SetDeferStatus(missing) = nil, want error")
		}

		// SaveDefer allows FnSlug == "" with DeferStatusRejected sentinel and zero ScheduleStatus.
		if err := svc.SaveDefer(ctx, id, statev2.Defer{
			FnSlug:         "",
			HashedID:       "d-empty-slug-rej",
			ScheduleStatus: enums.DeferStatusRejected,
			Meta:           json.RawMessage{},
		}); err != nil {
			t.Fatalf("SaveDefer(empty FnSlug rejected sentinel): %v", err)
		}
		if err := svc.SaveDefer(ctx, id, statev2.Defer{
			FnSlug:   "app-fn",
			HashedID: "d-zero-status",
			Input:    json.RawMessage(`"z"`),
		}); err != nil {
			t.Fatalf("SaveDefer(zero ScheduleStatus): %v", err)
		}
		defers, _ = svc.LoadDefers(ctx, id)
		if defers["d-empty-slug-rej"].ScheduleStatus != enums.DeferStatusRejected || defers["d-empty-slug-rej"].FnSlug != "" {
			t.Fatalf("d-empty-slug-rej mismatch: %+v", defers["d-empty-slug-rej"])
		}
		if len(defers["d-empty-slug-rej"].Meta) != 0 {
			t.Fatalf("d-empty-slug-rej Meta = %q, want empty/nil", defers["d-empty-slug-rej"].Meta)
		}

		// AfterRun -> Rejected -> Aborted 4 MiB aggregate budget accounting:
		// transitioning to Rejected does NOT drop Input or release budget, so
		// subsequently transitioning to Aborted MUST still subtract len(Input).
		id2 := makeRunID(rng, clock)
		if _, err := svc.Create(ctx, basicCreateState(id2, clock)); err != nil {
			t.Fatalf("Create id2: %v", err)
		}
		if err := svc.SaveDefer(ctx, id2, statev2.Defer{
			FnSlug:         "app-fn",
			HashedID:       "d-ara",
			ScheduleStatus: enums.DeferStatusAfterRun,
			Input:          bigInput,
			Meta:           json.RawMessage(`{"k":"v"}`),
		}); err != nil {
			t.Fatalf("SaveDefer d-ara: %v", err)
		}
		if err := svc.SetDeferStatus(ctx, id2, "d-ara", enums.DeferStatusRejected); err != nil {
			t.Fatalf("SetDeferStatus d-ara Rejected: %v", err)
		}
		if err := svc.SaveDefer(ctx, id2, statev2.Defer{
			FnSlug:         "app-fn",
			HashedID:       "d-ara-over",
			ScheduleStatus: enums.DeferStatusAfterRun,
			Input:          overInput,
		}); !errors.Is(err, statev2.ErrDeferInputAggregateExceeded) {
			t.Fatalf("SaveDefer d-ara-over while Rejected err = %v, want ErrDeferInputAggregateExceeded", err)
		}
		if err := svc.SetDeferStatus(ctx, id2, "d-ara", enums.DeferStatusAborted); err != nil {
			t.Fatalf("SetDeferStatus d-ara Aborted: %v", err)
		}
		defers2, _ := svc.LoadDefers(ctx, id2)
		if len(defers2["d-ara"].Input) != 0 || string(defers2["d-ara"].Meta) != `{"k":"v"}` {
			t.Fatalf("d-ara after Rejected->Aborted = %+v, want empty Input and preserved Meta", defers2["d-ara"])
		}
		if err := svc.SaveDefer(ctx, id2, statev2.Defer{
			FnSlug:         "app-fn",
			HashedID:       "d-ara-ok",
			ScheduleStatus: enums.DeferStatusAfterRun,
			Input:          overInput,
		}); err != nil {
			t.Fatalf("SaveDefer d-ara-ok after Rejected->Aborted freed budget: %v", err)
		}
	})

	t.Run("InboxSemanticsAndMigrate", func(t *testing.T) {
		clock := sim.NewSimClock(time.Time{})
		rng := sim.NewRand(105)
		svc := newSvc(t, clock, rng, nil)
		ctx := context.Background()
		id := makeRunID(rng, clock)
		if _, err := svc.Create(ctx, basicCreateState(id, clock)); err != nil {
			t.Fatalf("Create: %v", err)
		}

		msgVal := []byte(`{"inngest/inbox":"ibx-1","data":"hello"}`)
		wake, err := svc.SaveInboxMessage(ctx, id, statev2.InboxMessage{
			StepID: "m1", Inbox: "ibx-1", Value: msgVal,
		})
		if err != nil || wake != nil {
			t.Fatalf("SaveInboxMessage(no wait) = (%+v, %v), want (nil, nil)", wake, err)
		}
		// Record wait with Seen="" -> immediately satisfied by m1 + records Answered.
		_ = svc.SavePending(ctx, id, []string{"w1"})
		wake, err = svc.RecordInboxWait(ctx, id, statev2.InboxWait{
			ID: "w1", Inbox: "ibx-1", Seen: "", ParallelCoalesceKey: "pck-1",
		})
		if err != nil || wake == nil || wake.MessageStep != "m1" || wake.Ended {
			t.Fatalf("RecordInboxWait(w1) = (%+v, %v), want MessageStep=m1", wake, err)
		}
		// Lost-response retry after w1 left Pending must return Answered m1, NOT Ended=true.
		wake, err = svc.RecordInboxWait(ctx, id, statev2.InboxWait{
			ID: "w1", Inbox: "ibx-1", Seen: "", ParallelCoalesceKey: "pck-1",
		})
		if err != nil || wake == nil || wake.MessageStep != "m1" || wake.Ended {
			t.Fatalf("RecordInboxWait(w1 retry) = (%+v, %v), want MessageStep=m1 Ended=false", wake, err)
		}
		// DeleteInboxWait clears wait & answered.
		if err := svc.DeleteInboxWait(ctx, id, "ibx-1", "w1"); err != nil {
			t.Fatalf("DeleteInboxWait: %v", err)
		}
		// Now retrying w1 (not in pending, not answered) returns Ended=true.
		wake, err = svc.RecordInboxWait(ctx, id, statev2.InboxWait{
			ID: "w1", Inbox: "ibx-1", Seen: "", ParallelCoalesceKey: "pck-1",
		})
		if err != nil || wake == nil || !wake.Ended {
			t.Fatalf("RecordInboxWait(after delete) = (%+v, %v), want Ended=true", wake, err)
		}
		// Redelivering m1 does NOT wake a newer wait w2 that already saw m1.
		wake, err = svc.RecordInboxWait(ctx, id, statev2.InboxWait{ID: "w2", Inbox: "ibx-1", Seen: "m1"})
		if err != nil || wake != nil {
			t.Fatalf("RecordInboxWait(w2 seen m1) = (%+v, %v), want (nil, nil)", wake, err)
		}
		wake, err = svc.SaveInboxMessage(ctx, id, statev2.InboxMessage{StepID: "m1", Inbox: "ibx-1", Value: msgVal})
		if err != nil || wake != nil {
			t.Fatalf("SaveInboxMessage(redeliver m1 <= Seen) = (%+v, %v), want (nil, nil)", wake, err)
		}
		// CloseInbox wakes w2 with Closed=true; later messages return ErrInboxClosed.
		wake, _, err = svc.CloseInbox(ctx, id, statev2.InboxClose{StepID: "c1", Inbox: "ibx-1"})
		if err != nil || wake == nil || !wake.Closed {
			t.Fatalf("CloseInbox = (%+v, %v), want Closed=true", wake, err)
		}
		if _, err := svc.SaveInboxMessage(ctx, id, statev2.InboxMessage{StepID: "m2", Inbox: "ibx-1", Value: msgVal}); !errors.Is(err, statev2.ErrInboxClosed) {
			t.Fatalf("SaveInboxMessage(after close) err = %v, want ErrInboxClosed", err)
		}

		// SaveInboxMessage with JSON-escaped key {"inngest\/inbox":"ibx-esc",...} must wake wait.
		if wake, err := svc.RecordInboxWait(ctx, id, statev2.InboxWait{ID: "w-esc", Inbox: "ibx-esc"}); err != nil || wake != nil {
			t.Fatalf("RecordInboxWait(w-esc) = (%+v, %v), want (nil, nil)", wake, err)
		}
		wake, err = svc.SaveInboxMessage(ctx, id, statev2.InboxMessage{
			StepID: "m-esc",
			Inbox:  "ibx-esc",
			Value:  []byte(`{"inngest\/inbox":"ibx-esc","data":"escaped"}`),
		})
		if err != nil || wake == nil || wake.Wait.ID != "w-esc" || wake.MessageStep != "m-esc" {
			t.Fatalf("SaveInboxMessage(escaped key) = (%+v, %v), want wake(w-esc, m-esc)", wake, err)
		}
	})

	t.Run("FinalizationClaimTokenFencing", func(t *testing.T) {
		clock := sim.NewSimClock(time.Time{})
		rng := sim.NewRand(106)
		svc := newSvc(t, clock, rng, nil)
		ctx := context.Background()
		md := statev2.Metadata{ID: makeRunID(rng, clock)}

		c1, supported, err := statev2.TryClaimFinalization(ctx, svc, md)
		if err != nil || !supported || !c1.Claimed() {
			t.Fatalf("Claim 1 = (%v, %v, %v), want (true, true, nil)", c1.Claimed(), supported, err)
		}
		if cfg.noopFinalizationClaim {
			cDup, dupSup, dupErr := statev2.TryClaimFinalization(ctx, svc, md)
			if dupErr != nil || !dupSup || !cDup.Claimed() {
				t.Fatalf("No-op Claim dup = (%v, %v, %v), want (true, true, nil)", cDup.Claimed(), dupSup, dupErr)
			}
			if err := c1.Release(ctx); err != nil {
				t.Fatalf("c1.Release: %v", err)
			}
			if err := cDup.Release(ctx); err != nil {
				t.Fatalf("cDup.Release: %v", err)
			}
			return
		}
		cDup, _, err := statev2.TryClaimFinalization(ctx, svc, md)
		if err != nil || cDup.Claimed() {
			t.Fatalf("Claim dup = (%v, %v), want (false, nil)", cDup.Claimed(), err)
		}
		// Advance past 24h TTL so c1 expires, then acquire c2.
		clock.Advance(consts.FunctionIdempotencyPeriod + time.Second)
		c2, _, err := statev2.TryClaimFinalization(ctx, svc, md)
		if err != nil || !c2.Claimed() {
			t.Fatalf("Claim 2 after expiry = (%v, %v), want (true, nil)", c2.Claimed(), err)
		}
		// Late c1.Release MUST NOT release c2!
		if err := c1.Release(ctx); err != nil {
			t.Fatalf("c1.Release: %v", err)
		}
		c3, _, err := statev2.TryClaimFinalization(ctx, svc, md)
		if err != nil || c3.Claimed() {
			t.Fatalf("Claim 3 = (%v, %v), want (false, nil) — c1.Release clobbered c2!", c3.Claimed(), err)
		}
		// c2.Release frees the claim so c4 succeeds.
		if err := c2.Release(ctx); err != nil {
			t.Fatalf("c2.Release: %v", err)
		}
		c4, _, err := statev2.TryClaimFinalization(ctx, svc, md)
		if err != nil || !c4.Claimed() {
			t.Fatalf("Claim 4 after c2.Release = (%v, %v), want (true, nil)", c4.Claimed(), err)
		}

		// Explicit key scoping: scoped by (AccountID, Idempotency) ignoring FunctionID.
		acct1 := rng.NewUUID()
		acct2 := rng.NewUUID()
		fn1 := rng.NewUUID()
		fn2 := rng.NewUUID()
		env1 := rng.NewUUID()
		app1 := rng.NewUUID()
		mdExpA := statev2.Metadata{
			ID: statev2.ID{
				RunID:      rng.NewULID(uint64(clock.NowMS())),
				FunctionID: fn1,
				Tenant:     statev2.Tenant{AppID: app1, EnvID: env1, AccountID: acct1},
			},
			Config: statev2.Config{Idempotency: "shared-fin-key"},
		}
		mdExpB := statev2.Metadata{
			ID: statev2.ID{
				RunID:      rng.NewULID(uint64(clock.NowMS()) + 1),
				FunctionID: fn2, // different FunctionID, same AccountID + key
				Tenant:     statev2.Tenant{AppID: app1, EnvID: env1, AccountID: acct1},
			},
			Config: statev2.Config{Idempotency: "shared-fin-key"},
		}
		mdExpOtherAcct := statev2.Metadata{
			ID: statev2.ID{
				RunID:      rng.NewULID(uint64(clock.NowMS()) + 2),
				FunctionID: fn1,
				Tenant:     statev2.Tenant{AppID: app1, EnvID: env1, AccountID: acct2},
			},
			Config: statev2.Config{Idempotency: "shared-fin-key"},
		}
		ca, _, err := statev2.TryClaimFinalization(ctx, svc, mdExpA)
		if err != nil || !ca.Claimed() {
			t.Fatalf("Claim explicit A = (%v, %v), want (true, nil)", ca.Claimed(), err)
		}
		cb, _, err := statev2.TryClaimFinalization(ctx, svc, mdExpB)
		if err != nil || cb.Claimed() {
			t.Fatalf("Claim explicit B (same acct+key, diff fn) = (%v, %v), want (false, nil)", cb.Claimed(), err)
		}
		co, _, err := statev2.TryClaimFinalization(ctx, svc, mdExpOtherAcct)
		if err != nil || !co.Claimed() {
			t.Fatalf("Claim explicit other account = (%v, %v), want (true, nil)", co.Claimed(), err)
		}
		_ = ca.Release(ctx)
		cb2, _, err := statev2.TryClaimFinalization(ctx, svc, mdExpB)
		if err != nil || !cb2.Claimed() {
			t.Fatalf("Claim explicit B after A release = (%v, %v), want (true, nil)", cb2.Claimed(), err)
		}
		_ = cb2.Release(ctx)
		_ = co.Release(ctx)

		// Empty key namespace must NEVER collide with explicit Idempotency == RunID.String(),
		// and empty key must include FunctionID.
		runX := rng.NewULID(uint64(clock.NowMS()) + 3)
		mdEmpty := statev2.Metadata{
			ID: statev2.ID{
				RunID:      runX,
				FunctionID: fn1,
				Tenant:     statev2.Tenant{AppID: app1, EnvID: env1, AccountID: acct1},
			},
		}
		mdExplicitRunID := statev2.Metadata{
			ID: statev2.ID{
				RunID:      rng.NewULID(uint64(clock.NowMS()) + 4),
				FunctionID: fn1,
				Tenant:     statev2.Tenant{AppID: app1, EnvID: env1, AccountID: acct1},
			},
			Config: statev2.Config{Idempotency: runX.String()},
		}
		mdEmptyDiffFn := statev2.Metadata{
			ID: statev2.ID{
				RunID:      runX,
				FunctionID: fn2,
				Tenant:     statev2.Tenant{AppID: app1, EnvID: env1, AccountID: acct1},
			},
		}
		ce, _, err := statev2.TryClaimFinalization(ctx, svc, mdEmpty)
		if err != nil || !ce.Claimed() {
			t.Fatalf("Claim empty key = (%v, %v), want (true, nil)", ce.Claimed(), err)
		}
		cx, _, err := statev2.TryClaimFinalization(ctx, svc, mdExplicitRunID)
		if err != nil || !cx.Claimed() {
			t.Fatalf("Claim explicit Idempotency==RunID.String() collided with empty key: (%v, %v)", cx.Claimed(), err)
		}
		cf, _, err := statev2.TryClaimFinalization(ctx, svc, mdEmptyDiffFn)
		if err != nil || !cf.Claimed() {
			t.Fatalf("Claim empty key diff fn collided: (%v, %v)", cf.Claimed(), err)
		}
		_ = ce.Release(ctx)
		_ = cx.Release(ctx)
		_ = cf.Release(ctx)
	})

	t.Run("LookupIdempotencyAndOmitMetricsAndMetadataSize", func(t *testing.T) {
		clock := sim.NewSimClock(time.Time{})
		rng := sim.NewRand(107)
		svc := newSvc(t, clock, rng, nil)
		ctx := context.Background()
		id := makeRunID(rng, clock)

		if ent, err := svc.LookupIdempotency(ctx, id, "missing-key"); err != nil || ent != nil {
			t.Fatalf("LookupIdempotency(missing) = (%+v, %v), want (nil, nil)", ent, err)
		}
		cs := basicCreateState(id, clock)
		cs.Metadata.Config.Idempotency = "lk-1"
		if _, err := svc.Create(ctx, cs); err != nil {
			t.Fatalf("Create: %v", err)
		}
		if !cfg.runOnlyEngine {
			ent, err := svc.LookupIdempotency(ctx, id, "lk-1")
			if err != nil || ent == nil || ent.RunID != id.RunID || ent.IsTombstone {
				t.Fatalf("LookupIdempotency(live) = (%+v, %v), want (RunID=%v, tombstone=false)", ent, err, id.RunID)
			}
		}

		// SaveStep with WithMetadataSizeDelta + optional IncrementMetadataSize.
		mdCtx := state.WithMetadataSizeDelta(ctx, 128)
		if _, err := svc.SaveStep(mdCtx, id, "s1", []byte(`{"data":1}`)); err != nil {
			t.Fatalf("SaveStep: %v", err)
		}
		if inc, ok := svc.(statev2.MetadataSizeIncrementer); ok {
			if err := inc.IncrementMetadataSize(ctx, id, 64); err != nil {
				t.Fatalf("IncrementMetadataSize: %v", err)
			}
		}
		mdFull, err := svc.LoadMetadata(ctx, id)
		if err != nil {
			t.Fatalf("LoadMetadata full: %v", err)
		}
		if mdFull.Metrics.StepCount != 1 || len(mdFull.Stack) != 1 {
			t.Fatalf("LoadMetadata full metrics=%+v stack=%v", mdFull.Metrics, mdFull.Stack)
		}
		if _, ok := svc.(statev2.MetadataSizeIncrementer); ok {
			if mdFull.Metrics.MetadataSize < 192 {
				t.Fatalf("MetadataSize = %d, want >= 192", mdFull.Metrics.MetadataSize)
			}
		}

		// OmitStackAndStepMetrics must still return Config & MetadataSize while allowing stack/step metrics to be omitted.
		mdLight, err := svc.LoadMetadata(ctx, id, statev2.OmitStackAndStepMetrics())
		if err != nil {
			t.Fatalf("LoadMetadata OmitStackAndStepMetrics: %v", err)
		}
		if mdLight.ID != id || mdLight.Config.Idempotency != "lk-1" {
			t.Fatalf("LoadMetadata light config mismatch: %+v", mdLight)
		}

		// Delete tombstones idempotency entry; advancing >24h expires it.
		if err := svc.Delete(ctx, id); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if !cfg.runOnlyEngine {
			ent, err := svc.LookupIdempotency(ctx, id, "lk-1")
			if err != nil || ent == nil || ent.RunID != id.RunID || !ent.IsTombstone {
				t.Fatalf("LookupIdempotency(tombstone) = (%+v, %v), want (RunID=%v, tombstone=true)", ent, err, id.RunID)
			}
			clock.Advance(consts.FunctionIdempotencyPeriod + time.Second)
			ent, err = svc.LookupIdempotency(ctx, id, "lk-1")
			if err != nil || ent != nil {
				t.Fatalf("LookupIdempotency(expired) = (%+v, %v), want (nil, nil)", ent, err)
			}
		}
	})

	t.Run("DefersMaxCountAndSaveRejected", func(t *testing.T) {
		clock := sim.NewSimClock(time.Time{})
		rng := sim.NewRand(108)
		svc := newSvc(t, clock, rng, nil)
		ctx := context.Background()
		id := makeRunID(rng, clock)
		if _, err := svc.Create(ctx, basicCreateState(id, clock)); err != nil {
			t.Fatalf("Create: %v", err)
		}
		if err := svc.SaveRejectedDefer(ctx, id, "app-fn", "rej-0"); err != nil {
			t.Fatalf("SaveRejectedDefer: %v", err)
		}
		// Fill remaining MaxDefersPerRun - 1 slots.
		for i := 1; i < consts.MaxDefersPerRun; i++ {
			err := svc.SaveDefer(ctx, id, statev2.Defer{
				FnSlug:         "app-fn",
				HashedID:       fmt.Sprintf("d-%d", i),
				ScheduleStatus: enums.DeferStatusAfterRun,
				Input:          json.RawMessage(`"x"`),
			})
			if err != nil {
				t.Fatalf("SaveDefer %d: %v", i, err)
			}
		}
		// 21st defer must return ErrDeferLimitExceeded and NOT write a sentinel.
		err := svc.SaveDefer(ctx, id, statev2.Defer{
			FnSlug:         "app-fn",
			HashedID:       "d-overflow",
			ScheduleStatus: enums.DeferStatusAfterRun,
			Input:          json.RawMessage(`"x"`),
		})
		if !errors.Is(err, statev2.ErrDeferLimitExceeded) {
			t.Fatalf("SaveDefer overflow err = %v, want ErrDeferLimitExceeded", err)
		}
		defers, _ := svc.LoadDefers(ctx, id)
		if _, exists := defers["d-overflow"]; exists {
			t.Fatalf("MaxDefersPerRun overflow wrote a sentinel; must not write row")
		}
		if defers["rej-0"].ScheduleStatus != enums.DeferStatusRejected {
			t.Fatalf("rej-0 status = %v, want Rejected", defers["rej-0"].ScheduleStatus)
		}
	})

	t.Run("InboxBatchTimeoutCapsAndMigrate", func(t *testing.T) {
		clock := sim.NewSimClock(time.Time{})
		rng := sim.NewRand(109)
		svc := newSvc(t, clock, rng, nil)
		ctx := context.Background()
		id := makeRunID(rng, clock)
		if _, err := svc.Create(ctx, basicCreateState(id, clock)); err != nil {
			t.Fatalf("Create: %v", err)
		}

		// MaxSteps / MaxStateSize enforcement.
		if _, err := svc.SaveInboxMessage(ctx, id, statev2.InboxMessage{
			StepID: "m-over-sz", Inbox: "ibx", Value: []byte(`{"inngest/inbox":"ibx","v":"1234567890"}`), MaxStateSize: 5,
		}); !errors.Is(err, statev2.ErrInboxStateFull) {
			t.Fatalf("MaxStateSize err = %v, want ErrInboxStateFull", err)
		}
		m1 := []byte(`{"inngest/inbox":"ibx","n":1}`)
		m2 := []byte(`{"inngest/inbox":"ibx","n":2}`)
		if _, err := svc.SaveInboxMessage(ctx, id, statev2.InboxMessage{StepID: "m1", Inbox: "ibx", Value: m1}); err != nil {
			t.Fatalf("SaveInboxMessage m1: %v", err)
		}
		if _, err := svc.SaveInboxMessage(ctx, id, statev2.InboxMessage{StepID: "m2", Inbox: "ibx", Value: m2}); err != nil {
			t.Fatalf("SaveInboxMessage m2: %v", err)
		}
		if _, err := svc.SaveInboxMessage(ctx, id, statev2.InboxMessage{
			StepID: "m-over-cnt", Inbox: "ibx", Value: m1, MaxSteps: 2,
		}); !errors.Is(err, statev2.ErrInboxStepsFull) {
			t.Fatalf("MaxSteps err = %v, want ErrInboxStepsFull", err)
		}

		// Batch with Max=1 cuts at m1.
		maxOne := 1
		wake, err := svc.RecordInboxWait(ctx, id, statev2.InboxWait{
			ID: "b1", Inbox: "ibx", Batch: &statev2.InboxBatch{Max: &maxOne},
		})
		if err != nil || wake == nil {
			t.Fatalf("RecordInboxWait batch max=1 = (%+v, %v), want wake", wake, err)
		}
		steps, _ := svc.LoadStepsWithIDs(ctx, id, []string{"b1"})
		if string(steps["b1"]) != `{"cut":"m1"}` {
			t.Fatalf("batch max=1 cut = %s, want {\"cut\":\"m1\"}", steps["b1"])
		}

		// Batch Drain with no new messages past m2 writes {"cut":null}.
		wake, err = svc.RecordInboxWait(ctx, id, statev2.InboxWait{
			ID: "b2", Inbox: "ibx", Seen: "m2", Batch: &statev2.InboxBatch{Drain: true},
		})
		if err != nil || wake == nil {
			t.Fatalf("RecordInboxWait drain = (%+v, %v), want wake", wake, err)
		}
		steps, _ = svc.LoadStepsWithIDs(ctx, id, []string{"b2"})
		if string(steps["b2"]) != `{"cut":null}` {
			t.Fatalf("batch drain cut = %s, want {\"cut\":null}", steps["b2"])
		}

		// TimeoutInboxWait fenced by waitID: mismatched waitID is no-op, matching waitID saves timeout payload.
		if _, err := svc.RecordInboxWait(ctx, id, statev2.InboxWait{ID: "wt-1", Inbox: "ibx", Seen: "m2"}); err != nil {
			t.Fatalf("RecordInboxWait wt-1: %v", err)
		}
		if tw, err := svc.TimeoutInboxWait(ctx, id, "ibx", "wrong-id", []byte(`null`)); err != nil || tw != nil {
			t.Fatalf("TimeoutInboxWait(wrong id) = (%+v, %v), want (nil, nil)", tw, err)
		}
		tw, err := svc.TimeoutInboxWait(ctx, id, "ibx", "wt-1", []byte(`null`))
		if err != nil || tw == nil || !tw.TimedOut {
			t.Fatalf("TimeoutInboxWait(wt-1) = (%+v, %v), want TimedOut=true", tw, err)
		}

		// Migrate round-trip into a fresh RunID preserves metadata, steps, stack, pending, defers, and inbox waits.
		_ = svc.SavePending(ctx, id, []string{"pend-x"})
		_ = svc.SaveDefer(ctx, id, statev2.Defer{
			FnSlug: "app-fn", HashedID: "mig-d1", ScheduleStatus: enums.DeferStatusAfterRun,
			Input: json.RawMessage(`{"k":"v"}`), Meta: json.RawMessage(`{"m":2}`),
		})
		srcState, err := svc.LoadState(ctx, id)
		if err != nil {
			t.Fatalf("LoadState src: %v", err)
		}
		srcStack, _ := svc.LoadStack(ctx, id)
		srcPend, _ := svc.LoadPending(ctx, id)
		srcDef, _ := svc.LoadDefers(ctx, id)
		srcIW, _ := svc.LoadInboxWaits(ctx, id)
		srcIn, _ := svc.LoadStepInputs(ctx, id)

		dstID := makeRunID(rng, clock)
		dstMD := srcState.Metadata
		dstMD.ID = dstID
		dstMD.Config.Idempotency = "mig-dst-1"
		mig := statev2.MigrateState{
			Metadata:     dstMD,
			Events:       srcState.Events,
			Steps:        srcState.Steps,
			StepInputs:   srcIn,
			Stack:        srcStack,
			PendingSteps: srcPend,
			Defers:       srcDef,
			InboxWaits:   srcIW,
		}
		// Migrate must be idempotent when called twice.
		if err := svc.Migrate(ctx, mig); err != nil {
			t.Fatalf("Migrate 1: %v", err)
		}
		if err := svc.Migrate(ctx, mig); err != nil {
			t.Fatalf("Migrate 2 (idempotent): %v", err)
		}
		dstSt, err := svc.LoadState(ctx, dstID)
		if err != nil {
			t.Fatalf("LoadState dst: %v", err)
		}
		if len(dstSt.Steps) != len(srcState.Steps) || dstSt.Metadata.Metrics.StepCount != srcState.Metadata.Metrics.StepCount {
			t.Fatalf("Migrate steps mismatch: src=%d dst=%d", len(srcState.Steps), len(dstSt.Steps))
		}
		dstDef, _ := svc.LoadDefers(ctx, dstID)
		if len(dstDef) != len(srcDef) || string(dstDef["mig-d1"].Input) != `{"k":"v"}` {
			t.Fatalf("Migrate defers mismatch: %+v", dstDef)
		}
		if !cfg.runOnlyEngine && !cfg.redisCompatMode {
			// Migrating with an explicit idempotency key must register it on
			// ShardKindIdem so LookupIdempotency finds it and duplicate Create
			// with a different RunID is rejected.
			ent, err := svc.LookupIdempotency(ctx, dstID, "mig-dst-1")
			if err != nil {
				t.Fatalf("LookupIdempotency after Migrate: %v", err)
			}
			if ent == nil || ent.RunID != dstID.RunID || ent.IsTombstone {
				t.Fatalf("LookupIdempotency after Migrate = %+v, want live entry for %s", ent, dstID.RunID)
			}
			dupID := dstID
			dupID.RunID = rng.NewULID(uint64(clock.NowMS()) + 99)
			dupCS := basicCreateState(dupID, clock)
			dupCS.Metadata.Config.Idempotency = "mig-dst-1"
			dupSt, err := svc.Create(ctx, dupCS)
			if !errors.Is(err, state.ErrIdentifierExists) || dupSt.Metadata.ID.RunID != dstID.RunID {
				t.Fatalf("Create(dupID, idem=mig-dst-1) after Migrate = (RunID=%v, err=%v), want (RunID=%v, ErrIdentifierExists)",
					dupSt.Metadata.ID.RunID, err, dstID.RunID)
			}
		}
	})

	t.Run("MigratePreservesExistingIdempotencyKey", func(t *testing.T) {
		if cfg.runOnlyEngine {
			t.Skip("cross-RunID explicit idempotency key preservation is enforced by ShardKindIdem")
		}
		clock := sim.NewSimClock(time.Time{})
		rng := sim.NewRand(110)
		svc := newSvc(t, clock, rng, nil)
		ctx := context.Background()

		r1 := makeRunID(rng, clock)
		cs1 := basicCreateState(r1, clock)
		cs1.Metadata.Config.Idempotency = "K"
		st1, err := svc.Create(ctx, cs1)
		if err != nil {
			t.Fatalf("Create r1: %v", err)
		}

		// Migrate r1 in place with a different Config.Idempotency ("K2");
		// the pre-existing idempotency claim for "K" -> r1 must remain intact.
		migMD := st1.Metadata
		migMD.Config.Idempotency = "K2"
		if err := svc.Migrate(ctx, statev2.MigrateState{
			Metadata: migMD,
			Events:   st1.Events,
		}); err != nil {
			t.Fatalf("Migrate r1: %v", err)
		}

		r2 := r1
		r2.RunID = rng.NewULID(uint64(clock.NowMS()) + 1)
		cs2 := basicCreateState(r2, clock)
		cs2.Metadata.Config.Idempotency = "K"
		dupSt, err := svc.Create(ctx, cs2)
		if !errors.Is(err, state.ErrIdentifierExists) || dupSt.Metadata.ID.RunID != r1.RunID {
			t.Fatalf("Create(r2, idem=K) after Migrate(r1, idem=K2) = (RunID=%v, err=%v), want (RunID=%v, ErrIdentifierExists)",
				dupSt.Metadata.ID.RunID, err, r1.RunID)
		}
	})

	t.Run("MigrateDeleteDoesNotResurrectAfterTombstoneWindow", func(t *testing.T) {
		if cfg.redisCompatMode {
			t.Skip("legacy redis_state Delete only tombstones post-Migrate metadata key and New resurrects missing RunID")
		}
		if cfg.runOnlyEngine {
			t.Skip("24h cross-RunID explicit idempotency tombstones live on ShardKindIdem")
		}
		clock := sim.NewSimClock(time.Time{})
		rng := sim.NewRand(114)
		svc := newSvc(t, clock, rng, nil)
		ctx := context.Background()

		r1 := makeRunID(rng, clock)
		cs1 := basicCreateState(r1, clock)
		cs1.Metadata.Config.Idempotency = "K"
		st1, err := svc.Create(ctx, cs1)
		if err != nil {
			t.Fatalf("Create r1: %v", err)
		}

		migMD := st1.Metadata
		migMD.Config.Idempotency = "K2"
		if err := svc.Migrate(ctx, statev2.MigrateState{
			Metadata: migMD,
			Events:   st1.Events,
		}); err != nil {
			t.Fatalf("Migrate r1: %v", err)
		}
		if err := svc.Delete(ctx, r1); err != nil {
			t.Fatalf("Delete r1: %v", err)
		}

		// Advance past 5-minute RunIndex tombstone retention while still within
		// the 24h idempotency TTL window.
		clock.Advance(6 * time.Minute)

		r2 := r1
		r2.RunID = rng.NewULID(uint64(clock.NowMS()) + 1)
		cs2 := basicCreateState(r2, clock)
		cs2.Metadata.Config.Idempotency = "K"
		gotSt, err := svc.Create(ctx, cs2)
		if !errors.Is(err, state.ErrIdentifierTombstone) && !errors.Is(err, state.ErrIdentifierExists) {
			t.Fatalf("Create(r2, idem=K) after Migrate(r1, K2)+Delete(r1)+6m = (RunID=%v, err=%v), want ErrIdentifierTombstone or ErrIdentifierExists (never nil)",
				gotSt.Metadata.ID.RunID, err)
		}
		if gotSt.Metadata.ID.RunID != r1.RunID {
			t.Fatalf("Create(r2, idem=K) returned RunID=%v, want original r1=%v", gotSt.Metadata.ID.RunID, r1.RunID)
		}
		if ex, exErr := svc.Exists(ctx, r1); exErr != nil || ex {
			t.Fatalf("Exists(r1) = (%v, %v), want (false, nil) — deleted run r1 was resurrected!", ex, exErr)
		}
		if ex, exErr := svc.Exists(ctx, r2); exErr != nil || ex {
			t.Fatalf("Exists(r2) = (%v, %v), want (false, nil)", ex, exErr)
		}
	})

	t.Run("Large64BitIntRoundTrip", func(t *testing.T) {
		if strconv.IntSize < 64 {
			t.Skip("requires 64-bit int")
		}
		clock := sim.NewSimClock(time.Time{})
		rng := sim.NewRand(111)
		svc := newSvc(t, clock, rng, nil)
		ctx := context.Background()

		bigBase := int(uint64(1) << 31)
		wantFnVer := bigBase + 5
		wantReqVer := bigBase + 7
		wantMaxAttempts := bigBase + 9
		wantBatchMax := bigBase + 11

		id := makeRunID(rng, clock)
		cs := basicCreateState(id, clock)
		cs.Metadata.Config.FunctionVersion = wantFnVer
		cs.Metadata.Config.RequestVersion = wantReqVer
		if _, err := svc.Create(ctx, cs); err != nil {
			t.Fatalf("Create: %v", err)
		}
		md, err := svc.LoadMetadata(ctx, id)
		if err != nil {
			t.Fatalf("LoadMetadata: %v", err)
		}
		if md.Config.FunctionVersion != wantFnVer || md.Config.RequestVersion != wantReqVer {
			t.Fatalf("64-bit versions mismatch: fnVer=%d reqVer=%d, want fnVer=%d reqVer=%d",
				md.Config.FunctionVersion, md.Config.RequestVersion, wantFnVer, wantReqVer)
		}

		// Record a pending wait on an empty inbox so LoadInboxWaits observes both
		// MaxAttempts and Batch.Max without immediate batch completion.
		wake, err := svc.RecordInboxWait(ctx, id, statev2.InboxWait{
			ID:          "w-big64",
			Inbox:       "ibx-big64",
			MaxAttempts: &wantMaxAttempts,
			Batch:       &statev2.InboxBatch{Max: &wantBatchMax},
		})
		if err != nil || wake != nil {
			t.Fatalf("RecordInboxWait(big64) = (%+v, %v), want (nil, nil)", wake, err)
		}
		iw, err := svc.LoadInboxWaits(ctx, id)
		if err != nil {
			t.Fatalf("LoadInboxWaits: %v", err)
		}
		if len(iw.Waits) != 1 {
			t.Fatalf("LoadInboxWaits len = %d, want 1", len(iw.Waits))
		}
		gotW := iw.Waits[0]
		if gotW.MaxAttempts == nil || *gotW.MaxAttempts != wantMaxAttempts {
			t.Fatalf("InboxWait.MaxAttempts = %v, want %d", gotW.MaxAttempts, wantMaxAttempts)
		}
		if gotW.Batch == nil || gotW.Batch.Max == nil || *gotW.Batch.Max != wantBatchMax {
			t.Fatalf("InboxWait.Batch.Max = %+v, want %d", gotW.Batch, wantBatchMax)
		}
	})

	t.Run("LoadEventsWhitespaceCompaction", func(t *testing.T) {
		clock := sim.NewSimClock(time.Time{})
		rng := sim.NewRand(112)
		svc := newSvc(t, clock, rng, nil)
		ctx := context.Background()

		// 1. Pretty/unsorted JSON events round-trip as semantically equivalent
		// JSON with accurate EventSize matching stored event bytes.
		id := makeRunID(rng, clock)
		cs := basicCreateState(id, clock)
		rawEvt := json.RawMessage("{\n  \"z\": 1.0,\n  \"a\": \"ok\"\n}")
		cs.Events = []json.RawMessage{rawEvt}
		if _, err := svc.Create(ctx, cs); err != nil {
			t.Fatalf("Create: %v", err)
		}
		evts, err := svc.LoadEvents(ctx, id)
		if err != nil {
			t.Fatalf("LoadEvents: %v", err)
		}
		if len(evts) != 1 || !jsonEquivalent(evts[0], rawEvt) {
			t.Fatalf("LoadEvents = %q, want JSON equivalent to %s", evts, rawEvt)
		}
		md, err := svc.LoadMetadata(ctx, id)
		if err != nil {
			t.Fatalf("LoadMetadata: %v", err)
		}
		wantEventSize := 2 + len(evts[0])
		if md.Metrics.EventSize != wantEventSize {
			t.Fatalf("EventSize = %d, want %d", md.Metrics.EventSize, wantEventSize)
		}

		// 2. Create with Events: nil succeeds with EventSize == 2 ("[]") and
		// LoadEvents returns a non-nil empty slice.
		idNil := makeRunID(rng, clock)
		csNil := basicCreateState(idNil, clock)
		csNil.Events = nil
		stNil, err := svc.Create(ctx, csNil)
		if err != nil {
			t.Fatalf("Create(Events: nil): %v", err)
		}
		if stNil.Metadata.Metrics.EventSize != 2 {
			t.Fatalf("Create(Events: nil) EventSize = %d, want 2", stNil.Metadata.Metrics.EventSize)
		}
		mdNil, err := svc.LoadMetadata(ctx, idNil)
		if err != nil {
			t.Fatalf("LoadMetadata(Events: nil): %v", err)
		}
		if mdNil.Metrics.EventSize != 2 {
			t.Fatalf("LoadMetadata(Events: nil) EventSize = %d, want 2", mdNil.Metrics.EventSize)
		}
		evtsNil, err := svc.LoadEvents(ctx, idNil)
		if err != nil {
			t.Fatalf("LoadEvents(Events: nil): %v", err)
		}
		if evtsNil == nil || len(evtsNil) != 0 {
			t.Fatalf("LoadEvents(Events: nil) = %#v, want non-nil empty slice []json.RawMessage{}", evtsNil)
		}

		// 3. Create with a nil element in Events returns an error.
		idBad := makeRunID(rng, clock)
		csBad := basicCreateState(idBad, clock)
		csBad.Events = []json.RawMessage{nil}
		if _, err := svc.Create(ctx, csBad); err == nil {
			t.Fatalf("Create(Events: []json.RawMessage{nil}) = nil, want error")
		}
	})

	t.Run("IncrementMetadataSizeNegativeDelta", func(t *testing.T) {
		clock := sim.NewSimClock(time.Time{})
		rng := sim.NewRand(113)
		svc := newSvc(t, clock, rng, nil)
		inc, ok := svc.(statev2.MetadataSizeIncrementer)
		if !ok {
			t.Skip("service does not implement MetadataSizeIncrementer")
		}
		ctx := context.Background()

		id := makeRunID(rng, clock)
		if _, err := svc.Create(ctx, basicCreateState(id, clock)); err != nil {
			t.Fatalf("Create: %v", err)
		}
		if err := inc.IncrementMetadataSize(ctx, id, -50); err != nil {
			t.Fatalf("IncrementMetadataSize(-50): %v", err)
		}
		md, err := svc.LoadMetadata(ctx, id)
		if err != nil {
			t.Fatalf("LoadMetadata: %v", err)
		}
		if md.Metrics.MetadataSize != -50 {
			t.Fatalf("MetadataSize = %d, want -50", md.Metrics.MetadataSize)
		}
	})
}

// FuzzConfig controls RunDifferentialFuzz.
type FuzzConfig struct {
	Seed    uint64
	Ops     int
	MaxRuns int
	// RedisCompatMode restricts fuzz operations that trigger legacy multi-key
	// Redis artifacts (orphan keys from SaveDefer/RecordInboxWait on deleted
	// runs, slow retry loops on deleted ConsumePause, and JSON-wrapper
	// StateSize accounting on CreateState.StepInputs). Leave false for our
	// custom state store engine!
	RedisCompatMode bool
	// NoopFinalizationClaim asserts no-op at-least-once ClaimFinalization
	// semantics on target instead of mutual exclusion against Oracle.
	NoopFinalizationClaim bool
	// RunOnlyEngine restricts fuzzing to RunID-scoped dedup (no cross-RunID
	// explicit idempotency collisions or LookupIdempotency) for standalone Run
	// engines without ShardKindIdem.
	RunOnlyEngine bool
}

// RunDifferentialFuzz executes a seeded deterministic workload against both
// Oracle (ground truth) and a Target v2.RunService, asserting exact parity on
// every return value, error, and (when Target implements ConservationReporter)
// zero resource leaks after deleting all live runs at quiescence.
//
// It returns a hex-encoded SHA-256 hash of the entire operation transcript so
// callers can assert bit-for-bit identical determinism across runs with the
// same Seed.
func RunDifferentialFuzz(t *testing.T, cfg FuzzConfig, newTarget ServiceFactory) string {
	t.Helper()
	if cfg.Ops <= 0 {
		cfg.Ops = 500
	}
	if cfg.MaxRuns <= 0 {
		cfg.MaxRuns = 16
	}

	clock := sim.NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	root := sim.NewRand(cfg.Seed)
	var oracleOpts []OracleOption
	if cfg.RunOnlyEngine {
		oracleOpts = append(oracleOpts, WithRunIndexTombstoneTTL(300*time.Second))
	}
	oracle := NewOracle(clock, root.Derive("oracle"), oracleOpts...)
	target := newTarget(t, clock, root.Derive("target"), nil)
	work := root.Derive("workload")
	ctx := context.Background()

	acctID := work.NewUUID()
	envID := work.NewUUID()
	appID := work.NewUUID()
	fnID := work.NewUUID()
	fnID2 := work.NewUUID()

	type trackedRun struct {
		id          statev2.ID
		idemKey     string
		stepIDs     []string
		deferIDs    []string
		waitIDs     []string
		inboxMsgIDs []string
		closeStepID string
	}
	type claimPair struct {
		o statev2.FinalizationClaim
		t statev2.FinalizationClaim
	}
	var pool []*trackedRun
	var migratedIDs []statev2.ID
	var claims []claimPair
	var trace []string
	stepSeq := 0

	// Shared step-ID pool used across SaveStep, SavePending, and ConsumePause
	// so overlapping pending/step retries are thoroughly exercised.
	const sharedStepPoolSize = 8
	sharedStepID := func() string {
		return fmt.Sprintf("step-%d", work.IntN(sharedStepPoolSize))
	}

	fail := func(step int, format string, args ...any) {
		t.Helper()
		t.Fatalf("differential fuzz mismatch (seed=%d step=%d): %s\nrecent trace:\n%s",
			cfg.Seed, step, fmt.Sprintf(format, args...), joinTail(trace, 20))
	}

	for opIdx := 0; opIdx < cfg.Ops; opIdx++ {
		// Advance virtual clock deterministically (occasionally jumping >24h for TTL expiry).
		if work.Chance(0.02) {
			clock.Advance(25 * time.Hour)
		} else {
			clock.Advance(work.DurationRange(time.Millisecond, 500*time.Millisecond))
		}

		// Pick an operation.
		roll := work.IntN(100)
		switch {
		case len(pool) == 0 || (len(pool) < cfg.MaxRuns && roll < 14):
			id := statev2.ID{
				RunID:      work.NewULID(uint64(clock.NowMS())),
				FunctionID: fnID,
				Tenant:     statev2.Tenant{AppID: appID, EnvID: envID, AccountID: acctID},
			}
			idem := ""
			if len(pool) > 0 && work.Chance(0.15) {
				// Retry an existing/deleted run's exact ID with empty Idempotency to fuzz tombstones.
				existing := pool[work.IntN(len(pool))]
				if existing.idemKey == "" {
					id = existing.id
				}
			} else if !cfg.RunOnlyEngine && work.Chance(0.6) {
				idem = fmt.Sprintf("idem-%d", work.IntN(cfg.MaxRuns))
			}
			cs := statev2.CreateState{
				Metadata: statev2.Metadata{
					ID: id,
					Config: *statev2.InitConfig(&statev2.Config{
						FunctionVersion: 1,
						RequestVersion:  consts.RequestVersionUnknown,
						ScheduledAt:     clock.Now(),
						Idempotency:     idem,
					}),
				},
				Events: []json.RawMessage{json.RawMessage(fmt.Sprintf(`{"n":%d}`, opIdx))},
			}
			if work.Chance(0.3) {
				stepSeq++
				cs.StepInputs = []state.MemoizedStep{{ID: sharedStepID(), Data: map[string]int{"v": stepSeq}}}
			}
			trace = append(trace, fmt.Sprintf("#%d Create(%s, idem=%q)", opIdx, id.RunID, idem))
			oSt, oErr := oracle.Create(ctx, cs)
			tSt, tErr := target.Create(ctx, cs)
			if !sameErrorClass(oErr, tErr) {
				fail(opIdx, "Create err oracle=%v target=%v", oErr, tErr)
			}
			if oSt.Metadata.ID.RunID != tSt.Metadata.ID.RunID {
				fail(opIdx, "Create RunID oracle=%v target=%v", oSt.Metadata.ID.RunID, tSt.Metadata.ID.RunID)
			}
			if errors.Is(oErr, state.ErrIdentifierTombstone) {
				_ = oSt.Metadata.Config.EventID()
				_ = tSt.Metadata.Config.EventID()
			}
			if oErr == nil {
				pool = append(pool, &trackedRun{id: id, idemKey: idem})
			}

		case roll < 30:
			r := pool[work.IntN(len(pool))]
			var sid string
			var payload []byte
			if len(r.stepIDs) > 0 && work.Chance(0.4) {
				sid = r.stepIDs[work.IntN(len(r.stepIDs))]
				if work.Chance(0.6) {
					// Fetch existing payload from oracle for exact idempotent retry.
					existing, _ := oracle.LoadStepsWithIDs(ctx, r.id, []string{sid})
					payload = existing[sid]
					if payload == nil {
						payload = []byte(fmt.Sprintf(`{"data":%d}`, opIdx))
					}
				} else {
					payload = []byte(fmt.Sprintf(`{"diff":%d}`, opIdx))
				}
			} else if work.Chance(0.6) {
				sid = sharedStepID()
				payload = []byte(fmt.Sprintf(`{"data":%d}`, opIdx))
			} else {
				stepSeq++
				sid = fmt.Sprintf("step-%d", sharedStepPoolSize+stepSeq)
				payload = []byte(fmt.Sprintf(`{"data":%d}`, stepSeq))
			}
			stepCtx := ctx
			if work.Chance(0.25) {
				stepCtx = state.WithMetadataSizeDelta(ctx, work.IntN(64)+1)
			}
			trace = append(trace, fmt.Sprintf("#%d SaveStep(%s, %s)", opIdx, r.id.RunID, sid))
			oPend, oErr := oracle.SaveStep(stepCtx, r.id, sid, payload)
			tPend, tErr := target.SaveStep(stepCtx, r.id, sid, payload)
			if !sameErrorClass(oErr, tErr) || oPend != tPend {
				fail(opIdx, "SaveStep oracle=(%v,%v) target=(%v,%v)", oPend, oErr, tPend, tErr)
			}
			if oErr == nil {
				r.stepIDs = append(r.stepIDs, sid)
			}

		case roll < 38:
			r := pool[work.IntN(len(pool))]
			if cfg.RedisCompatMode {
				if ok, _ := oracle.Exists(ctx, r.id); !ok {
					continue
				}
			}
			nPend := work.IntN(5)
			pends := make([]string, nPend)
			for i := 0; i < nPend; i++ {
				switch {
				case len(r.stepIDs) > 0 && work.Chance(0.35):
					// Re-add an already-saved step to pending to test idempotent SaveStep pending parity.
					pends[i] = r.stepIDs[work.IntN(len(r.stepIDs))]
				case len(r.waitIDs) > 0 && work.Chance(0.35):
					pends[i] = r.waitIDs[work.IntN(len(r.waitIDs))]
				default:
					pends[i] = sharedStepID()
				}
			}
			trace = append(trace, fmt.Sprintf("#%d SavePending(%s, %v)", opIdx, r.id.RunID, pends))
			oErr := oracle.SavePending(ctx, r.id, pends)
			tErr := target.SavePending(ctx, r.id, pends)
			if !sameErrorClass(oErr, tErr) {
				fail(opIdx, "SavePending err oracle=%v target=%v", oErr, tErr)
			}

		case roll < 44:
			r := pool[work.IntN(len(pool))]
			mc := statev2.MutableConfig{
				StartedAt:      clock.Now(),
				RequestVersion: work.IntN(4) - 1,
				ForceStepPlan:  work.Chance(0.5),
				HasAI:          work.Chance(0.4),
			}
			trace = append(trace, fmt.Sprintf("#%d UpdateMetadata(%s)", opIdx, r.id.RunID))
			oErr := oracle.UpdateMetadata(ctx, r.id, mc)
			tErr := target.UpdateMetadata(ctx, r.id, mc)
			if !sameErrorClass(oErr, tErr) {
				fail(opIdx, "UpdateMetadata err oracle=%v target=%v", oErr, tErr)
			}

		case roll < 52:
			r := pool[work.IntN(len(pool))]
			if cfg.RedisCompatMode {
				if ok, _ := oracle.Exists(ctx, r.id); !ok {
					continue
				}
			}
			hid := fmt.Sprintf("def-%d", work.IntN(6))
			if work.Chance(0.35) {
				fnSlug := "app-fn"
				if work.Chance(0.3) {
					fnSlug = ""
				}
				trace = append(trace, fmt.Sprintf("#%d SaveRejectedDefer(%s, %q, %s)", opIdx, r.id.RunID, fnSlug, hid))
				oErr := oracle.SaveRejectedDefer(ctx, r.id, fnSlug, hid)
				tErr := target.SaveRejectedDefer(ctx, r.id, fnSlug, hid)
				if !sameErrorClass(oErr, tErr) {
					fail(opIdx, "SaveRejectedDefer err oracle=%v target=%v", oErr, tErr)
				}
				if oErr == nil {
					r.deferIDs = append(r.deferIDs, hid)
				}
			} else {
				var meta json.RawMessage
				switch work.IntN(3) {
				case 0:
					meta = json.RawMessage(`{"m":1}`)
				case 1:
					meta = json.RawMessage{} // empty non-nil
				default:
					meta = nil
				}
				d := statev2.Defer{
					FnSlug:         "app-fn",
					HashedID:       hid,
					ScheduleStatus: enums.DeferStatusAfterRun,
					Input:          json.RawMessage(fmt.Sprintf(`{"d":%d}`, opIdx)),
					Meta:           meta,
				}
				if work.Chance(0.2) {
					d.FnSlug = ""
					d.ScheduleStatus = enums.DeferStatusRejected
					d.Input = nil
				}
				trace = append(trace, fmt.Sprintf("#%d SaveDefer(%s, %s)", opIdx, r.id.RunID, hid))
				oErr := oracle.SaveDefer(ctx, r.id, d)
				tErr := target.SaveDefer(ctx, r.id, d)
				if !sameErrorClass(oErr, tErr) {
					fail(opIdx, "SaveDefer err oracle=%v target=%v", oErr, tErr)
				}
				if oErr == nil {
					r.deferIDs = append(r.deferIDs, hid)
				}
			}

		case roll < 57:
			r := pool[work.IntN(len(pool))]
			hid := fmt.Sprintf("def-%d", work.IntN(6))
			var st enums.DeferStatus
			switch work.IntN(3) {
			case 0:
				st = enums.DeferStatusScheduled
			case 1:
				st = enums.DeferStatusAborted
			default:
				st = enums.DeferStatusRejected
			}
			trace = append(trace, fmt.Sprintf("#%d SetDeferStatus(%s, %s, %v)", opIdx, r.id.RunID, hid, st))
			oErr := oracle.SetDeferStatus(ctx, r.id, hid, st)
			tErr := target.SetDeferStatus(ctx, r.id, hid, st)
			if (oErr == nil) != (tErr == nil) {
				fail(opIdx, "SetDeferStatus err oracle=%v target=%v", oErr, tErr)
			}

		case roll < 62:
			r := pool[work.IntN(len(pool))]
			if cfg.RedisCompatMode {
				if ok, _ := oracle.Exists(ctx, r.id); !ok {
					continue
				}
			}
			dk := ""
			if work.Chance(0.85) {
				if work.Chance(0.5) {
					dk = sharedStepID()
				} else {
					dk = fmt.Sprintf("pause-%d", work.IntN(4))
				}
			}
			var data any
			switch work.IntN(3) {
			case 0:
				data = nil
			case 1:
				data = []byte(fmt.Sprintf(`{"p":%d}`, work.IntN(3)))
			default:
				data = map[string]int{"p": work.IntN(3)}
			}
			p := state.Pause{
				Identifier: state.PauseIdentifier{
					RunID:      r.id.RunID,
					FunctionID: r.id.FunctionID,
					AccountID:  r.id.Tenant.AccountID,
				},
				WorkspaceID: r.id.Tenant.EnvID,
				DataKey:     dk,
			}
			trace = append(trace, fmt.Sprintf("#%d ConsumePause(%s, dk=%q)", opIdx, r.id.RunID, dk))
			oRes, oErr := oracle.ConsumePause(ctx, p, state.ConsumePauseOpts{Data: data})
			tRes, tErr := target.ConsumePause(ctx, p, state.ConsumePauseOpts{Data: data})
			if !sameErrorClass(oErr, tErr) || oRes != tRes {
				fail(opIdx, "ConsumePause oracle=(%+v,%v) target=(%+v,%v)", oRes, oErr, tRes, tErr)
			}

		case roll < 67:
			r := pool[work.IntN(len(pool))]
			if !cfg.RunOnlyEngine && work.Chance(0.6) {
				lookupKey := r.idemKey
				if work.Chance(0.2) {
					lookupKey = ""
				}
				trace = append(trace, fmt.Sprintf("#%d LookupIdempotency(%s, %q)", opIdx, r.id.RunID, lookupKey))
				oEnt, oErr := oracle.LookupIdempotency(ctx, r.id, lookupKey)
				tEnt, tErr := target.LookupIdempotency(ctx, r.id, lookupKey)
				if !sameErrorClass(oErr, tErr) || (oEnt == nil) != (tEnt == nil) || (oEnt != nil && *oEnt != *tEnt) {
					fail(opIdx, "LookupIdempotency oracle=(%+v,%v) target=(%+v,%v)", oEnt, oErr, tEnt, tErr)
				}
			} else if tInc, ok := target.(statev2.MetadataSizeIncrementer); ok {
				if cfg.RedisCompatMode {
					if exists, _ := oracle.Exists(ctx, r.id); !exists {
						continue
					}
				}
				delta := work.IntN(256) + 1
				if work.Chance(0.25) {
					delta = -(work.IntN(512) + 1)
				}
				trace = append(trace, fmt.Sprintf("#%d IncrementMetadataSize(%s, %d)", opIdx, r.id.RunID, delta))
				oErr := oracle.IncrementMetadataSize(ctx, r.id, delta)
				tErr := tInc.IncrementMetadataSize(ctx, r.id, delta)
				if !sameErrorClass(oErr, tErr) {
					fail(opIdx, "IncrementMetadataSize oracle=%v target=%v", oErr, tErr)
				}
			}

		case roll < 73:
			r := pool[work.IntN(len(pool))]
			inbox := fmt.Sprintf("ibx-%d", work.IntN(2))
			var sid string
			var val []byte
			if len(r.inboxMsgIDs) > 0 && work.Chance(0.3) {
				sid = r.inboxMsgIDs[work.IntN(len(r.inboxMsgIDs))]
				if work.Chance(0.6) {
					existing, _ := oracle.LoadStepsWithIDs(ctx, r.id, []string{sid})
					val = existing[sid]
				}
			}
			if sid == "" || val == nil {
				stepSeq++
				if sid == "" {
					sid = fmt.Sprintf("im-%d", stepSeq)
				}
				if work.Chance(0.25) {
					val = []byte(fmt.Sprintf(`{"inngest\/inbox":%q,"n":%d}`, inbox, stepSeq))
				} else {
					val = []byte(fmt.Sprintf(`{"inngest/inbox":%q,"n":%d}`, inbox, stepSeq))
				}
			}
			msg := statev2.InboxMessage{StepID: sid, Inbox: inbox, Value: val}
			if work.Chance(0.1) {
				msg.MaxSteps = work.IntN(5) + 1
			}
			if work.Chance(0.1) {
				msg.MaxStateSize = work.IntN(200) + 10
			}
			trace = append(trace, fmt.Sprintf("#%d SaveInboxMessage(%s, %s, %s)", opIdx, r.id.RunID, inbox, sid))
			oW, oErr := oracle.SaveInboxMessage(ctx, r.id, msg)
			tW, tErr := target.SaveInboxMessage(ctx, r.id, msg)
			if !sameErrorClass(oErr, tErr) || !sameInboxWake(oW, tW) {
				fail(opIdx, "SaveInboxMessage oracle=(%+v,%v) target=(%+v,%v)", oW, oErr, tW, tErr)
			}
			if oErr == nil {
				r.inboxMsgIDs = append(r.inboxMsgIDs, sid)
			}

		case roll < 79:
			r := pool[work.IntN(len(pool))]
			if cfg.RedisCompatMode {
				if ok, _ := oracle.Exists(ctx, r.id); !ok {
					continue
				}
			}
			inbox := fmt.Sprintf("ibx-%d", work.IntN(2))
			var wid string
			if len(r.waitIDs) > 0 && work.Chance(0.35) {
				wid = r.waitIDs[work.IntN(len(r.waitIDs))]
			} else {
				stepSeq++
				wid = fmt.Sprintf("iw-%d", stepSeq)
			}
			w := statev2.InboxWait{ID: wid, Inbox: inbox}
			if len(r.inboxMsgIDs) > 0 && work.Chance(0.4) {
				w.Seen = r.inboxMsgIDs[work.IntN(len(r.inboxMsgIDs))]
			}
			if work.Chance(0.45) {
				w.ParallelCoalesceKey = "pck-1"
			}
			switch work.IntN(5) {
			case 0:
				m := work.IntN(2) + 1
				w.Batch = &statev2.InboxBatch{Max: &m}
			case 1:
				w.Batch = &statev2.InboxBatch{Drain: true}
			case 2:
				w.Batch = &statev2.InboxBatch{Unread: true}
			}
			trace = append(trace, fmt.Sprintf("#%d RecordInboxWait(%s, %s, %s, pck=%q, batch=%v)", opIdx, r.id.RunID, inbox, wid, w.ParallelCoalesceKey, w.Batch != nil))
			oW, oErr := oracle.RecordInboxWait(ctx, r.id, w)
			tW, tErr := target.RecordInboxWait(ctx, r.id, w)
			if !sameErrorClass(oErr, tErr) || !sameInboxWake(oW, tW) {
				fail(opIdx, "RecordInboxWait oracle=(%+v,%v) target=(%+v,%v)", oW, oErr, tW, tErr)
			}
			if oErr == nil {
				r.waitIDs = append(r.waitIDs, wid)
			}

		case roll < 86:
			r := pool[work.IntN(len(pool))]
			inbox := fmt.Sprintf("ibx-%d", work.IntN(2))
			switch work.IntN(3) {
			case 0:
				wid := "missing-wait"
				if len(r.waitIDs) > 0 && work.Chance(0.7) {
					wid = r.waitIDs[work.IntN(len(r.waitIDs))]
				}
				payload := []byte(`null`)
				if work.Chance(0.5) {
					payload = []byte(fmt.Sprintf(`{"timeout":%d}`, opIdx))
				}
				trace = append(trace, fmt.Sprintf("#%d TimeoutInboxWait(%s, %s, %s)", opIdx, r.id.RunID, inbox, wid))
				oW, oErr := oracle.TimeoutInboxWait(ctx, r.id, inbox, wid, payload)
				tW, tErr := target.TimeoutInboxWait(ctx, r.id, inbox, wid, payload)
				if !sameErrorClass(oErr, tErr) || !sameInboxWake(oW, tW) {
					fail(opIdx, "TimeoutInboxWait oracle=(%+v,%v) target=(%+v,%v)", oW, oErr, tW, tErr)
				}
			case 1:
				if cfg.RedisCompatMode {
					if ok, _ := oracle.Exists(ctx, r.id); !ok {
						continue
					}
				}
				csid := r.closeStepID
				if csid == "" || work.Chance(0.6) {
					stepSeq++
					csid = fmt.Sprintf("ic-%d", stepSeq)
				}
				trace = append(trace, fmt.Sprintf("#%d CloseInbox(%s, %s, %s)", opIdx, r.id.RunID, inbox, csid))
				oW, oPend, oErr := oracle.CloseInbox(ctx, r.id, statev2.InboxClose{StepID: csid, Inbox: inbox})
				tW, tPend, tErr := target.CloseInbox(ctx, r.id, statev2.InboxClose{StepID: csid, Inbox: inbox})
				if !sameErrorClass(oErr, tErr) || oPend != tPend || !sameInboxWake(oW, tW) {
					fail(opIdx, "CloseInbox oracle=(%+v,%v,%v) target=(%+v,%v,%v)", oW, oPend, oErr, tW, tPend, tErr)
				}
				if oErr == nil {
					r.closeStepID = csid
				}
			default:
				wid := "missing-wait"
				if len(r.waitIDs) > 0 && work.Chance(0.75) {
					wid = r.waitIDs[work.IntN(len(r.waitIDs))]
				}
				trace = append(trace, fmt.Sprintf("#%d DeleteInboxWait(%s, %s, %s)", opIdx, r.id.RunID, inbox, wid))
				oErr := oracle.DeleteInboxWait(ctx, r.id, inbox, wid)
				tErr := target.DeleteInboxWait(ctx, r.id, inbox, wid)
				if !sameErrorClass(oErr, tErr) {
					fail(opIdx, "DeleteInboxWait err oracle=%v target=%v", oErr, tErr)
				}
			}

		case roll < 90:
			if len(claims) > 0 && work.Chance(0.4) {
				idx := work.IntN(len(claims))
				cp := claims[idx]
				trace = append(trace, fmt.Sprintf("#%d ReleaseFinalization(%d)", opIdx, idx))
				oErr := cp.o.Release(ctx)
				tErr := cp.t.Release(ctx)
				if !sameErrorClass(oErr, tErr) {
					fail(opIdx, "ReleaseFinalization err oracle=%v target=%v", oErr, tErr)
				}
				if work.Chance(0.7) {
					claims = append(claims[:idx], claims[idx+1:]...)
				}
			} else {
				r := pool[work.IntN(len(pool))]
				md := statev2.Metadata{
					ID:     r.id,
					Config: statev2.Config{Idempotency: r.idemKey},
				}
				if work.Chance(0.35) {
					md.ID.FunctionID = fnID2
				}
				if work.Chance(0.2) {
					md.Config.Idempotency = r.id.RunID.String()
				}
				trace = append(trace, fmt.Sprintf("#%d ClaimFinalization(%s, fn2=%v, idem=%q)", opIdx, md.ID.RunID, md.ID.FunctionID == fnID2, md.Config.Idempotency))
				oC, oSup, oErr := statev2.TryClaimFinalization(ctx, oracle, md)
				tC, tSup, tErr := statev2.TryClaimFinalization(ctx, target, md)
				if oSup && tSup {
					if cfg.NoopFinalizationClaim {
						if tErr != nil || !tC.Claimed() {
							fail(opIdx, "ClaimFinalization no-op target=(%v,%v), want (true,nil)", tC.Claimed(), tErr)
						}
					} else if !sameErrorClass(oErr, tErr) || oC.Claimed() != tC.Claimed() {
						fail(opIdx, "ClaimFinalization oracle=(%v,%v) target=(%v,%v)", oC.Claimed(), oErr, tC.Claimed(), tErr)
					}
					if oErr == nil && oC.Claimed() {
						claims = append(claims, claimPair{o: oC, t: tC})
					}
				}
			}

		case roll < 93:
			r := pool[work.IntN(len(pool))]
			if ok, _ := oracle.Exists(ctx, r.id); !ok {
				continue
			}
			srcState, err := oracle.LoadState(ctx, r.id)
			if err != nil {
				continue
			}
			srcStack, _ := oracle.LoadStack(ctx, r.id)
			srcSteps, _ := oracle.LoadStepsWithIDs(ctx, r.id, srcStack)
			srcIn, _ := oracle.LoadStepInputs(ctx, r.id)
			srcPend, _ := oracle.LoadPending(ctx, r.id)
			srcDef, _ := oracle.LoadDefers(ctx, r.id)
			srcIW, _ := oracle.LoadInboxWaits(ctx, r.id)
			if cfg.RedisCompatMode {
				// Redis Migrate does not persist InboxWaits.Answered entries.
				srcIW.Answered = nil
			}
			dstID := statev2.ID{
				RunID:      work.NewULID(uint64(clock.NowMS())),
				FunctionID: r.id.FunctionID,
				Tenant:     r.id.Tenant,
			}
			dstMD := srcState.Metadata
			dstMD.ID = dstID
			dstMD.Config.Idempotency = ""
			mig := statev2.MigrateState{
				Metadata:     dstMD,
				Events:       srcState.Events,
				Steps:        srcSteps,
				StepInputs:   srcIn,
				Stack:        srcStack,
				PendingSteps: srcPend,
				Defers:       srcDef,
				InboxWaits:   srcIW,
			}
			trace = append(trace, fmt.Sprintf("#%d Migrate(%s -> %s)", opIdx, r.id.RunID, dstID.RunID))
			oErr := oracle.Migrate(ctx, mig)
			tErr := target.Migrate(ctx, mig)
			if !sameErrorClass(oErr, tErr) {
				fail(opIdx, "Migrate err oracle=%v target=%v", oErr, tErr)
			}
			if oErr == nil {
				migratedIDs = append(migratedIDs, dstID)
				if err := assertRunsEqual(ctx, oracle, target, dstID, cfg.RedisCompatMode); err != nil {
					fail(opIdx, "post-Migrate VerifyRun(%s): %v", dstID.RunID, err)
				}
			}

		case roll < 96:
			r := pool[work.IntN(len(pool))]
			trace = append(trace, fmt.Sprintf("#%d VerifyRun(%s)", opIdx, r.id.RunID))
			if err := assertRunsEqual(ctx, oracle, target, r.id, cfg.RedisCompatMode); err != nil {
				fail(opIdx, "VerifyRun(%s): %v", r.id.RunID, err)
			}

		default:
			idx := work.IntN(len(pool))
			r := pool[idx]
			if cfg.RedisCompatMode && r.idemKey != "" {
				// Redis Delete blindly tombstones the idempotency key without checking
				// ownership, so skip deleting an older run whose expired key was reused.
				if ent, _ := oracle.LookupIdempotency(ctx, r.id, r.idemKey); ent != nil && ent.RunID != r.id.RunID {
					continue
				}
			}
			trace = append(trace, fmt.Sprintf("#%d Delete(%s)", opIdx, r.id.RunID))
			oErr := oracle.Delete(ctx, r.id)
			tErr := target.Delete(ctx, r.id)
			if !sameErrorClass(oErr, tErr) {
				fail(opIdx, "Delete err oracle=%v target=%v", oErr, tErr)
			}
			if err := assertRunsEqual(ctx, oracle, target, r.id, cfg.RedisCompatMode); err != nil {
				fail(opIdx, "post-Delete VerifyRun(%s): %v", r.id.RunID, err)
			}
		}
	}

	// Quiescence cleanup: delete all remaining runs and assert zero leaked resources.
	for _, r := range pool {
		_ = oracle.Delete(ctx, r.id)
		if err := target.Delete(ctx, r.id); err != nil {
			t.Fatalf("quiescence Delete(%s): %v", r.id.RunID, err)
		}
	}
	for _, id := range migratedIDs {
		_ = oracle.Delete(ctx, id)
		if err := target.Delete(ctx, id); err != nil {
			t.Fatalf("quiescence Delete migrated(%s): %v", id.RunID, err)
		}
	}
	if cr, ok := target.(sim.ConservationReporter); ok {
		if err := sim.VerifyConservation(cr); err != nil {
			t.Fatalf("seed=%d %v", cfg.Seed, err)
		}
	}

	h := sha256.New()
	for _, line := range trace {
		_, _ = h.Write([]byte(line))
		_, _ = h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func jsonEquivalent(a, b []byte) bool {
	if bytes.Equal(a, b) {
		return true
	}
	var va, vb any
	if err := json.Unmarshal(a, &va); err != nil {
		return false
	}
	if err := json.Unmarshal(b, &vb); err != nil {
		return false
	}
	return reflect.DeepEqual(va, vb)
}

func sameInboxWake(a, b *statev2.InboxWake) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.Wait.ID == b.Wait.ID &&
		a.Wait.Inbox == b.Wait.Inbox &&
		a.MessageStep == b.MessageStep &&
		a.Closed == b.Closed &&
		a.TimedOut == b.TimedOut &&
		a.Ended == b.Ended &&
		a.HasPending == b.HasPending
}

func sameInboxWait(a, b statev2.InboxWait) bool {
	if a.ID != b.ID || a.Inbox != b.Inbox || a.Seen != b.Seen || a.ParallelCoalesceKey != b.ParallelCoalesceKey {
		return false
	}
	if (a.MaxAttempts == nil) != (b.MaxAttempts == nil) {
		return false
	}
	if a.MaxAttempts != nil && *a.MaxAttempts != *b.MaxAttempts {
		return false
	}
	if (a.Batch == nil) != (b.Batch == nil) {
		return false
	}
	if a.Batch != nil {
		if a.Batch.Drain != b.Batch.Drain || a.Batch.Unread != b.Batch.Unread {
			return false
		}
		if (a.Batch.Max == nil) != (b.Batch.Max == nil) {
			return false
		}
		if a.Batch.Max != nil && *a.Batch.Max != *b.Batch.Max {
			return false
		}
	}
	return true
}

func sameInboxWaitSet(a, b statev2.InboxWaitSet) bool {
	if len(a.Waits) != len(b.Waits) || len(a.Closed) != len(b.Closed) || len(a.Answered) != len(b.Answered) {
		return false
	}
	for i := range a.Waits {
		if !sameInboxWait(a.Waits[i], b.Waits[i]) {
			return false
		}
	}
	for i := range a.Closed {
		if a.Closed[i] != b.Closed[i] {
			return false
		}
	}
	for i := range a.Answered {
		if a.Answered[i] != b.Answered[i] {
			return false
		}
	}
	return true
}

func equalPtr[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func assertRunsEqual(ctx context.Context, a, b statev2.RunService, id statev2.ID, redisCompat bool) error {
	aEx, aErr := a.Exists(ctx, id)
	bEx, bErr := b.Exists(ctx, id)
	if !sameErrorClass(aErr, bErr) || aEx != bEx {
		return fmt.Errorf("Exists a=(%v,%v) b=(%v,%v)", aEx, aErr, bEx, bErr)
	}
	aMD, aErr := a.LoadMetadata(ctx, id)
	bMD, bErr := b.LoadMetadata(ctx, id)
	if !sameErrorClass(aErr, bErr) {
		return fmt.Errorf("LoadMetadata err a=%v b=%v", aErr, bErr)
	}
	if aErr == nil {
		stateSizeMismatch := aMD.Metrics.StateSize != bMD.Metrics.StateSize
		if redisCompat {
			stateSizeMismatch = false // Redis New includes JSON wrapper bytes for CreateState.StepInputs.
		}
		if aMD.ID != bMD.ID ||
			aMD.Config.FunctionVersion != bMD.Config.FunctionVersion ||
			aMD.Config.SpanID != bMD.Config.SpanID ||
			!equalPtr(aMD.Config.BatchID, bMD.Config.BatchID) ||
			!equalPtr(aMD.Config.ReplayID, bMD.Config.ReplayID) ||
			!equalPtr(aMD.Config.OriginalRunID, bMD.Config.OriginalRunID) ||
			!equalPtr(aMD.Config.PriorityFactor, bMD.Config.PriorityFactor) ||
			!aMD.Config.StartedAt.Equal(bMD.Config.StartedAt) ||
			!aMD.Config.ScheduledAt.Equal(bMD.Config.ScheduledAt) ||
			aMD.Config.HasAI != bMD.Config.HasAI ||
			aMD.Config.ForceStepPlan != bMD.Config.ForceStepPlan ||
			aMD.Config.RequestVersion != bMD.Config.RequestVersion ||
			aMD.Config.Idempotency != bMD.Config.Idempotency ||
			aMD.Metrics.EventSize != bMD.Metrics.EventSize ||
			aMD.Metrics.StepCount != bMD.Metrics.StepCount ||
			stateSizeMismatch ||
			aMD.Metrics.MetadataSize != bMD.Metrics.MetadataSize {
			return fmt.Errorf("Metadata mismatch a=%+v b=%+v", aMD, bMD)
		}
	}
	aLight, aLightErr := a.LoadMetadata(ctx, id, statev2.OmitStackAndStepMetrics())
	bLight, bLightErr := b.LoadMetadata(ctx, id, statev2.OmitStackAndStepMetrics())
	if !sameErrorClass(aLightErr, bLightErr) {
		return fmt.Errorf("LoadMetadata(OmitStackAndStepMetrics) err a=%v b=%v", aLightErr, bLightErr)
	}
	if aLightErr == nil {
		if aLight.ID != bLight.ID ||
			aLight.Config.FunctionVersion != bLight.Config.FunctionVersion ||
			aLight.Config.SpanID != bLight.Config.SpanID ||
			!equalPtr(aLight.Config.BatchID, bLight.Config.BatchID) ||
			!equalPtr(aLight.Config.ReplayID, bLight.Config.ReplayID) ||
			!equalPtr(aLight.Config.OriginalRunID, bLight.Config.OriginalRunID) ||
			!equalPtr(aLight.Config.PriorityFactor, bLight.Config.PriorityFactor) ||
			!aLight.Config.StartedAt.Equal(bLight.Config.StartedAt) ||
			aLight.Config.HasAI != bLight.Config.HasAI ||
			aLight.Config.ForceStepPlan != bLight.Config.ForceStepPlan ||
			aLight.Config.RequestVersion != bLight.Config.RequestVersion ||
			aLight.Config.Idempotency != bLight.Config.Idempotency ||
			aLight.Metrics.EventSize != bLight.Metrics.EventSize ||
			aLight.Metrics.MetadataSize != bLight.Metrics.MetadataSize {
			return fmt.Errorf("LoadMetadata(OmitStackAndStepMetrics) mismatch a=%+v b=%+v", aLight, bLight)
		}
		if !redisCompat {
			if len(aLight.Stack) != 0 || len(bLight.Stack) != 0 ||
				aLight.Metrics.StepCount != 0 || bLight.Metrics.StepCount != 0 ||
				aLight.Metrics.StateSize != 0 || bLight.Metrics.StateSize != 0 {
				return fmt.Errorf("LoadMetadata(OmitStackAndStepMetrics) did not omit stack/metrics a=%+v b=%+v", aLight, bLight)
			}
		}
	}
	aEvts, aEvtsErr := a.LoadEvents(ctx, id)
	bEvts, bEvtsErr := b.LoadEvents(ctx, id)
	if !sameErrorClass(aEvtsErr, bEvtsErr) {
		return fmt.Errorf("LoadEvents err a=%v b=%v", aEvtsErr, bEvtsErr)
	}
	if aEvtsErr == nil {
		if len(aEvts) != len(bEvts) {
			return fmt.Errorf("LoadEvents len a=%d b=%d", len(aEvts), len(bEvts))
		}
		for i := range aEvts {
			if !jsonEquivalent(aEvts[i], bEvts[i]) {
				return fmt.Errorf("LoadEvents[%d] a=%s b=%s", i, aEvts[i], bEvts[i])
			}
		}
	}
	aStack, aStackErr := a.LoadStack(ctx, id)
	bStack, bStackErr := b.LoadStack(ctx, id)
	if !sameErrorClass(aStackErr, bStackErr) {
		return fmt.Errorf("LoadStack err a=%v b=%v", aStackErr, bStackErr)
	}
	if fmt.Sprint(aStack) != fmt.Sprint(bStack) {
		return fmt.Errorf("Stack a=%v b=%v", aStack, bStack)
	}
	aPend, aPendErr := a.LoadPending(ctx, id)
	bPend, bPendErr := b.LoadPending(ctx, id)
	if !sameErrorClass(aPendErr, bPendErr) {
		return fmt.Errorf("LoadPending err a=%v b=%v", aPendErr, bPendErr)
	}
	aPendSorted := append([]string(nil), aPend...)
	bPendSorted := append([]string(nil), bPend...)
	sort.Strings(aPendSorted)
	sort.Strings(bPendSorted)
	if fmt.Sprint(aPendSorted) != fmt.Sprint(bPendSorted) {
		return fmt.Errorf("LoadPending a=%v b=%v", aPendSorted, bPendSorted)
	}
	aSteps, aStepsErr := a.LoadSteps(ctx, id)
	bSteps, bStepsErr := b.LoadSteps(ctx, id)
	if !sameErrorClass(aStepsErr, bStepsErr) {
		return fmt.Errorf("LoadSteps err a=%v b=%v", aStepsErr, bStepsErr)
	}
	if len(aSteps) != len(bSteps) {
		return fmt.Errorf("LoadSteps len a=%d b=%d", len(aSteps), len(bSteps))
	}
	for k, av := range aSteps {
		if !bytes.Equal(av, bSteps[k]) {
			return fmt.Errorf("LoadSteps[%s] a=%s b=%s", k, av, bSteps[k])
		}
	}
	aStepIn, aStepInErr := a.LoadStepInputs(ctx, id)
	bStepIn, bStepInErr := b.LoadStepInputs(ctx, id)
	if !sameErrorClass(aStepInErr, bStepInErr) {
		return fmt.Errorf("LoadStepInputs err a=%v b=%v", aStepInErr, bStepInErr)
	}
	if len(aStepIn) != len(bStepIn) {
		return fmt.Errorf("LoadStepInputs len a=%d b=%d", len(aStepIn), len(bStepIn))
	}
	for k, av := range aStepIn {
		if !bytes.Equal(av, bStepIn[k]) {
			return fmt.Errorf("LoadStepInputs[%s] a=%s b=%s", k, av, bStepIn[k])
		}
	}
	// Compare LoadStepsWithIDs across all known step/input/stack IDs plus a
	// missing ID so output-only filtering parity is verified continuously.
	idSet := make(map[string]struct{}, len(aSteps)+len(aStepIn)+len(aStack)+1)
	for k := range aSteps {
		idSet[k] = struct{}{}
	}
	for k := range aStepIn {
		idSet[k] = struct{}{}
	}
	for _, s := range aStack {
		idSet[s] = struct{}{}
	}
	idSet["__missing_step__"] = struct{}{}
	queryIDs := make([]string, 0, len(idSet))
	for k := range idSet {
		queryIDs = append(queryIDs, k)
	}
	sort.Strings(queryIDs)
	aByID, aByIDErr := a.LoadStepsWithIDs(ctx, id, queryIDs)
	bByID, bByIDErr := b.LoadStepsWithIDs(ctx, id, queryIDs)
	if !sameErrorClass(aByIDErr, bByIDErr) {
		return fmt.Errorf("LoadStepsWithIDs err a=%v b=%v", aByIDErr, bByIDErr)
	}
	if len(aByID) != len(bByID) {
		return fmt.Errorf("LoadStepsWithIDs len a=%d b=%d", len(aByID), len(bByID))
	}
	for k, av := range aByID {
		bv, ok := bByID[k]
		if !ok || !bytes.Equal(av, bv) {
			return fmt.Errorf("LoadStepsWithIDs[%s] a=%s b=%s (present=%v)", k, av, bv, ok)
		}
	}
	aDef, aDefErr := a.LoadDefers(ctx, id)
	bDef, bDefErr := b.LoadDefers(ctx, id)
	if !sameErrorClass(aDefErr, bDefErr) {
		return fmt.Errorf("LoadDefers err a=%v b=%v", aDefErr, bDefErr)
	}
	if len(aDef) != len(bDef) {
		return fmt.Errorf("LoadDefers len a=%d b=%d", len(aDef), len(bDef))
	}
	for k, ad := range aDef {
		bd, ok := bDef[k]
		if !ok || ad.FnSlug != bd.FnSlug || ad.HashedID != bd.HashedID || ad.ScheduleStatus != bd.ScheduleStatus || !bytes.Equal(ad.Input, bd.Input) || !bytes.Equal(ad.Meta, bd.Meta) {
			return fmt.Errorf("Defer[%s] a=%+v b=%+v", k, ad, bd)
		}
	}
	aDefMeta, aDefMetaErr := a.LoadDefersMeta(ctx, id)
	bDefMeta, bDefMetaErr := b.LoadDefersMeta(ctx, id)
	if !sameErrorClass(aDefMetaErr, bDefMetaErr) {
		return fmt.Errorf("LoadDefersMeta err a=%v b=%v", aDefMetaErr, bDefMetaErr)
	}
	if len(aDefMeta) != len(bDefMeta) {
		return fmt.Errorf("LoadDefersMeta len a=%d b=%d", len(aDefMeta), len(bDefMeta))
	}
	for k, adm := range aDefMeta {
		bdm, ok := bDefMeta[k]
		if !ok || adm.FnSlug != bdm.FnSlug || adm.HashedID != bdm.HashedID || adm.ScheduleStatus != bdm.ScheduleStatus || !bytes.Equal(adm.Meta, bdm.Meta) {
			return fmt.Errorf("DeferMeta[%s] a=%+v b=%+v", k, adm, bdm)
		}
	}
	aIW, aIWErr := a.LoadInboxWaits(ctx, id)
	bIW, bIWErr := b.LoadInboxWaits(ctx, id)
	if !sameErrorClass(aIWErr, bIWErr) {
		return fmt.Errorf("LoadInboxWaits err a=%v b=%v", aIWErr, bIWErr)
	}
	if !sameInboxWaitSet(aIW, bIW) {
		return fmt.Errorf("LoadInboxWaits a=%+v b=%+v", aIW, bIW)
	}
	return nil
}

func isRunNotFoundCompat(err error) bool {
	return statev2.IsRunNotFound(err) || strings.Contains(err.Error(), statev2.ErrRunNotFound.Error())
}

func sameErrorClass(a, b error) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if isRunNotFoundCompat(a) && isRunNotFoundCompat(b) {
		return true
	}
	for _, sentinel := range []error{
		state.ErrEventNotFound,
		state.ErrIdentifierExists,
		state.ErrIdentifierTombstone,
		statev2.ErrIdempotentResponse,
		statev2.ErrDuplicateResponse,
		statev2.ErrDeferLimitExceeded,
		statev2.ErrDeferInputAggregateExceeded,
		statev2.ErrInboxClosed,
		statev2.ErrInboxStepsFull,
		statev2.ErrInboxStateFull,
	} {
		if errors.Is(a, sentinel) && errors.Is(b, sentinel) {
			return true
		}
	}
	return a.Error() == b.Error()
}

func makeRunID(rng *sim.Rand, clock *sim.SimClock) statev2.ID {
	return statev2.ID{
		RunID:      rng.NewULID(uint64(clock.NowMS())),
		FunctionID: rng.NewUUID(),
		Tenant: statev2.Tenant{
			AppID:     rng.NewUUID(),
			EnvID:     rng.NewUUID(),
			AccountID: rng.NewUUID(),
		},
	}
}

func basicCreateState(id statev2.ID, clock *sim.SimClock) statev2.CreateState {
	return statev2.CreateState{
		Metadata: statev2.Metadata{
			ID: id,
			Config: *statev2.InitConfig(&statev2.Config{
				FunctionVersion: 1,
				RequestVersion:  consts.RequestVersionUnknown,
				ScheduledAt:     clock.Now(),
			}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"evt"}`)},
	}
}

func joinTail(lines []string, n int) string {
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	var buf bytes.Buffer
	for _, l := range lines {
		buf.WriteString("  ")
		buf.WriteString(l)
		buf.WriteByte('\n')
	}
	return buf.String()
}
