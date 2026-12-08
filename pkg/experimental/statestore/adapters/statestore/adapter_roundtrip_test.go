package statestore_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution/state"
	"github.com/inngest/inngest/pkg/execution/state/redis_state"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/adapters/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/oklog/ulid/v2"
	"github.com/redis/rueidis"
)

type recordingPauseDeleter struct {
	mu    sync.Mutex
	calls []string
}

func (r *recordingPauseDeleter) DeletePausesForRun(_ context.Context, runID ulid.ULID, workspaceID uuid.UUID) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, runID.String()+":"+workspaceID.String())
	return nil
}

// TestEngineVsRedisDirectParity directly compares the Engine-backed RunService
// side-by-side against production redis_state.MustRunServiceV2 (miniredis)
// across all live-run operations and asserts identical results.
func TestEngineVsRedisDirectParity(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC))
	rng := sim.NewRand(8888)

	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis.Run: %v", err)
	}
	t.Cleanup(mr.Close)
	clock.OnAdvance(func(d time.Duration) {
		mr.FastForward(d)
	})

	rc, err := rueidis.NewClient(rueidis.ClientOption{
		InitAddress:  []string{mr.Addr()},
		DisableCache: true,
	})
	if err != nil {
		t.Fatalf("rueidis.NewClient: %v", err)
	}
	t.Cleanup(rc.Close)

	redisPD := &recordingPauseDeleter{}

	unsharded := redis_state.NewUnshardedClient(rc, redis_state.StateDefaultKey, redis_state.QueueDefaultKey)
	sharded := redis_state.NewShardedClient(redis_state.ShardedClientOpts{
		UnshardedClient:        unsharded,
		FunctionRunStateClient: rc,
		BatchClient:            rc,
		StateDefaultKey:        redis_state.StateDefaultKey,
		QueueDefaultKey:        redis_state.QueueDefaultKey,
		FnRunIsSharded:         redis_state.AlwaysShardOnRun,
	})
	mgr, err := redis_state.New(ctx, redis_state.WithShardedClient(sharded), redis_state.WithPauseDeleter(redisPD))
	if err != nil {
		t.Fatalf("redis_state.New: %v", err)
	}
	redisSvc := redis_state.MustRunServiceV2(mgr)

	emb, err := cluster.NewEmbedded(ctx, cluster.EmbeddedConfig{
		KeyTTL: 24 * time.Hour,
		Clock:  clock,
		EngineOpts: []engine.Option{
			engine.WithArenaBytes(32 << 20),
			engine.WithMaxRuns(4096),
			engine.WithPoisonOnFree(true),
		},
	})
	if err != nil {
		t.Fatalf("cluster.NewEmbedded: %v", err)
	}
	t.Cleanup(func() { _ = emb.Close() })
	eng := emb.RunEngine()
	engSvc := statestore.New(emb.Client())

	newID := func() statev2.ID {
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

	compareJSONBytes := func(t *testing.T, label string, a, b []byte) {
		t.Helper()
		var va, vb any
		if errA, errB := json.Unmarshal(a, &va), json.Unmarshal(b, &vb); errA == nil && errB == nil {
			if !reflect.DeepEqual(va, vb) {
				t.Fatalf("%s JSON mismatch: redis=%s engine=%s", label, a, b)
			}
			return
		}
		if !bytes.Equal(a, b) {
			t.Fatalf("%s bytes mismatch: redis=%q engine=%q", label, a, b)
		}
	}

	assertFullRunParity := func(t *testing.T, label string, id statev2.ID) {
		t.Helper()
		rMD, rErr := redisSvc.LoadMetadata(ctx, id)
		eMD, eErr := engSvc.LoadMetadata(ctx, id)
		if (rErr == nil) != (eErr == nil) {
			t.Fatalf("%s LoadMetadata err mismatch: redis=%v engine=%v", label, rErr, eErr)
		}
		if rErr == nil {
			if rMD.ID != eMD.ID ||
				rMD.Config.FunctionVersion != eMD.Config.FunctionVersion ||
				rMD.Config.RequestVersion != eMD.Config.RequestVersion ||
				rMD.Config.HasAI != eMD.Config.HasAI ||
				rMD.Config.ForceStepPlan != eMD.Config.ForceStepPlan ||
				rMD.Config.Idempotency != eMD.Config.Idempotency ||
				!rMD.Config.StartedAt.Equal(eMD.Config.StartedAt) ||
				!rMD.Config.ScheduledAt.Equal(eMD.Config.ScheduledAt) ||
				rMD.Metrics.StepCount != eMD.Metrics.StepCount ||
				rMD.Metrics.MetadataSize != eMD.Metrics.MetadataSize ||
				!reflect.DeepEqual(rMD.Stack, eMD.Stack) {
				t.Fatalf("%s LoadMetadata mismatch:\nredis=%+v\nengine=%+v", label, rMD, eMD)
			}
		}

		rEvts, rErr := redisSvc.LoadEvents(ctx, id)
		eEvts, eErr := engSvc.LoadEvents(ctx, id)
		if (rErr == nil) != (eErr == nil) || len(rEvts) != len(eEvts) {
			t.Fatalf("%s LoadEvents mismatch: redis=(%d,%v) engine=(%d,%v)", label, len(rEvts), rErr, len(eEvts), eErr)
		}
		for i := range rEvts {
			compareJSONBytes(t, fmt.Sprintf("%s.event[%d]", label, i), rEvts[i], eEvts[i])
		}

		rSteps, rErr := redisSvc.LoadSteps(ctx, id)
		eSteps, eErr := engSvc.LoadSteps(ctx, id)
		if rErr != nil || eErr != nil || len(rSteps) != len(eSteps) {
			t.Fatalf("%s LoadSteps mismatch: redis=(%d,%v) engine=(%d,%v)", label, len(rSteps), rErr, len(eSteps), eErr)
		}
		for k, rv := range rSteps {
			ev, ok := eSteps[k]
			if !ok {
				t.Fatalf("%s LoadSteps missing key %q in engine", label, k)
			}
			compareJSONBytes(t, label+".step."+k, rv, ev)
		}

		rStack, _ := redisSvc.LoadStack(ctx, id)
		eStack, _ := engSvc.LoadStack(ctx, id)
		if !reflect.DeepEqual(rStack, eStack) {
			t.Fatalf("%s LoadStack mismatch: redis=%v engine=%v", label, rStack, eStack)
		}

		rPend, _ := redisSvc.LoadPending(ctx, id)
		ePend, _ := engSvc.LoadPending(ctx, id)
		sort.Strings(rPend)
		sort.Strings(ePend)
		if !reflect.DeepEqual(rPend, ePend) {
			t.Fatalf("%s LoadPending mismatch: redis=%v engine=%v", label, rPend, ePend)
		}

		rDef, _ := redisSvc.LoadDefers(ctx, id)
		eDef, _ := engSvc.LoadDefers(ctx, id)
		if len(rDef) != len(eDef) {
			t.Fatalf("%s LoadDefers len mismatch: redis=%d engine=%d", label, len(rDef), len(eDef))
		}
		for k, rd := range rDef {
			ed, ok := eDef[k]
			if !ok || rd.FnSlug != ed.FnSlug || rd.HashedID != ed.HashedID || rd.ScheduleStatus != ed.ScheduleStatus ||
				!bytes.Equal(rd.Input, ed.Input) || !bytes.Equal(rd.Meta, ed.Meta) {
				t.Fatalf("%s LoadDefers[%s] mismatch: redis=%+v engine=%+v", label, k, rd, ed)
			}
		}

		rDM, _ := redisSvc.LoadDefersMeta(ctx, id)
		eDM, _ := engSvc.LoadDefersMeta(ctx, id)
		if !reflect.DeepEqual(rDM, eDM) {
			t.Fatalf("%s LoadDefersMeta mismatch: redis=%+v engine=%+v", label, rDM, eDM)
		}

		rIW, _ := redisSvc.LoadInboxWaits(ctx, id)
		eIW, _ := engSvc.LoadInboxWaits(ctx, id)
		sort.Slice(rIW.Waits, func(i, j int) bool { return rIW.Waits[i].Inbox < rIW.Waits[j].Inbox })
		sort.Slice(eIW.Waits, func(i, j int) bool { return eIW.Waits[i].Inbox < eIW.Waits[j].Inbox })
		sort.Strings(rIW.Closed)
		sort.Strings(eIW.Closed)
		sort.Slice(rIW.Answered, func(i, j int) bool {
			if rIW.Answered[i].Inbox != rIW.Answered[j].Inbox {
				return rIW.Answered[i].Inbox < rIW.Answered[j].Inbox
			}
			return rIW.Answered[i].WaitID < rIW.Answered[j].WaitID
		})
		sort.Slice(eIW.Answered, func(i, j int) bool {
			if eIW.Answered[i].Inbox != eIW.Answered[j].Inbox {
				return eIW.Answered[i].Inbox < eIW.Answered[j].Inbox
			}
			return eIW.Answered[i].WaitID < eIW.Answered[j].WaitID
		})
		if !reflect.DeepEqual(rIW, eIW) {
			t.Fatalf("%s LoadInboxWaits mismatch:\nredis=%+v\nengine=%+v", label, rIW, eIW)
		}
	}

	// 1. Create with whitespace-padded JSON event, Steps, and explicit Idempotency.
	id1 := newID()
	cs1 := statev2.CreateState{
		Metadata: statev2.Metadata{
			ID: id1,
			Config: *statev2.InitConfig(&statev2.Config{
				FunctionVersion: 3,
				RequestVersion:  consts.RequestVersionUnknown,
				ScheduledAt:     clock.Now(),
				Idempotency:     "direct-parity-k1",
			}),
		},
		Events: []json.RawMessage{json.RawMessage("{\n  \"a\": 1,\n  \"name\": \"direct/parity\"\n}")},
		Steps:  []state.MemoizedStep{{ID: "init-s", Data: map[string]any{"ok": true}}},
	}
	rSt1, rErr := redisSvc.Create(ctx, cs1)
	eSt1, eErr := engSvc.Create(ctx, cs1)
	if rErr != nil || eErr != nil || rSt1.Metadata.ID.RunID != eSt1.Metadata.ID.RunID {
		t.Fatalf("Create mismatch: redis=(%v,%v) engine=(%v,%v)", rSt1.Metadata.ID.RunID, rErr, eSt1.Metadata.ID.RunID, eErr)
	}
	assertFullRunParity(t, "after-Create", id1)

	// Duplicate Create returns ErrIdentifierExists with original RunID.
	idDup := id1
	idDup.RunID = rng.NewULID(uint64(clock.NowMS()) + 1)
	csDup := cs1
	csDup.Metadata.ID = idDup
	rDup, rErr := redisSvc.Create(ctx, csDup)
	eDup, eErr := engSvc.Create(ctx, csDup)
	if !errors.Is(rErr, state.ErrIdentifierExists) || !errors.Is(eErr, state.ErrIdentifierExists) ||
		rDup.Metadata.ID.RunID != id1.RunID || eDup.Metadata.ID.RunID != id1.RunID {
		t.Fatalf("dup Create mismatch: redis=(%v,%v) engine=(%v,%v)", rDup.Metadata.ID.RunID, rErr, eDup.Metadata.ID.RunID, eErr)
	}

	// 2. SavePending + SaveStep (normal, idempotent retry, duplicate) + ConsumePause.
	if err := redisSvc.SavePending(ctx, id1, []string{"s1", "p-pause", "s1"}); err != nil {
		t.Fatalf("redis SavePending: %v", err)
	}
	if err := engSvc.SavePending(ctx, id1, []string{"s1", "p-pause", "s1"}); err != nil {
		t.Fatalf("engine SavePending: %v", err)
	}
	s1Data := []byte(`{"data":"step-one"}`)
	rHP, rErr := redisSvc.SaveStep(ctx, id1, "s1", s1Data)
	eHP, eErr := engSvc.SaveStep(ctx, id1, "s1", s1Data)
	if rHP != eHP || rErr != nil || eErr != nil {
		t.Fatalf("SaveStep(s1): redis=(%v,%v) engine=(%v,%v)", rHP, rErr, eHP, eErr)
	}
	// Idempotent retry
	rHP, rErr = redisSvc.SaveStep(ctx, id1, "s1", s1Data)
	eHP, eErr = engSvc.SaveStep(ctx, id1, "s1", s1Data)
	if rHP != eHP || !errors.Is(rErr, statev2.ErrIdempotentResponse) || !errors.Is(eErr, statev2.ErrIdempotentResponse) {
		t.Fatalf("SaveStep(idempotent): redis=(%v,%v) engine=(%v,%v)", rHP, rErr, eHP, eErr)
	}
	// Duplicate with different payload
	rHP, rErr = redisSvc.SaveStep(ctx, id1, "s1", []byte(`{"data":"other"}`))
	eHP, eErr = engSvc.SaveStep(ctx, id1, "s1", []byte(`{"data":"other"}`))
	if rHP != eHP || !errors.Is(rErr, statev2.ErrDuplicateResponse) || !errors.Is(eErr, statev2.ErrDuplicateResponse) {
		t.Fatalf("SaveStep(dup): redis=(%v,%v) engine=(%v,%v)", rHP, rErr, eHP, eErr)
	}
	// ConsumePause (nil -> "null", idempotent, duplicate)
	pause := state.Pause{
		Identifier:  state.PauseIdentifier{RunID: id1.RunID, FunctionID: id1.FunctionID, AccountID: id1.Tenant.AccountID},
		WorkspaceID: id1.Tenant.EnvID,
		DataKey:     "p-pause",
	}
	rCP, rErr := redisSvc.ConsumePause(ctx, pause, state.ConsumePauseOpts{Data: nil})
	eCP, eErr := engSvc.ConsumePause(ctx, pause, state.ConsumePauseOpts{Data: nil})
	if rCP != eCP || rErr != nil || eErr != nil {
		t.Fatalf("ConsumePause(nil): redis=(%+v,%v) engine=(%+v,%v)", rCP, rErr, eCP, eErr)
	}
	rCP, rErr = redisSvc.ConsumePause(ctx, pause, state.ConsumePauseOpts{Data: map[string]int{"x": 1}})
	eCP, eErr = engSvc.ConsumePause(ctx, pause, state.ConsumePauseOpts{Data: map[string]int{"x": 1}})
	if rCP != eCP || rErr != nil || eErr != nil {
		t.Fatalf("ConsumePause(dup): redis=(%+v,%v) engine=(%+v,%v)", rCP, rErr, eCP, eErr)
	}

	// 3. UpdateMetadata + IncrementMetadataSize (positive & negative).
	mc1 := statev2.MutableConfig{StartedAt: clock.Now(), RequestVersion: 2, ForceStepPlan: true, HasAI: true}
	_ = redisSvc.UpdateMetadata(ctx, id1, mc1)
	_ = engSvc.UpdateMetadata(ctx, id1, mc1)
	clock.Advance(3 * time.Second)
	mc2 := statev2.MutableConfig{StartedAt: clock.Now(), RequestVersion: 4, ForceStepPlan: false, HasAI: false}
	_ = redisSvc.UpdateMetadata(ctx, id1, mc2)
	_ = engSvc.UpdateMetadata(ctx, id1, mc2)
	rInc := redisSvc.(statev2.MetadataSizeIncrementer)
	_ = rInc.IncrementMetadataSize(ctx, id1, 100)
	_ = engSvc.IncrementMetadataSize(ctx, id1, 100)
	_ = rInc.IncrementMetadataSize(ctx, id1, -250)
	_ = engSvc.IncrementMetadataSize(ctx, id1, -250)
	assertFullRunParity(t, "after-Metadata", id1)

	// 4. Defers: normal, FnSlug=="" Rejected sentinel, 4 MiB cap, SetDeferStatus(Aborted), SaveRejectedDefer.
	big3M := bytes.Repeat([]byte("a"), 3*1024*1024)
	big3M[0], big3M[len(big3M)-1] = '"', '"'
	over2M := bytes.Repeat([]byte("b"), 2*1024*1024)
	over2M[0], over2M[len(over2M)-1] = '"', '"'

	d1 := statev2.Defer{FnSlug: "app-fn", HashedID: "d1", ScheduleStatus: enums.DeferStatusAfterRun, Input: big3M, Meta: json.RawMessage(`{"m":1}`)}
	if rErr, eErr := redisSvc.SaveDefer(ctx, id1, d1), engSvc.SaveDefer(ctx, id1, d1); rErr != nil || eErr != nil {
		t.Fatalf("SaveDefer d1: redis=%v engine=%v", rErr, eErr)
	}
	dEmpty := statev2.Defer{FnSlug: "", HashedID: "d-empty-slug", ScheduleStatus: enums.DeferStatusRejected}
	if rErr, eErr := redisSvc.SaveDefer(ctx, id1, dEmpty), engSvc.SaveDefer(ctx, id1, dEmpty); rErr != nil || eErr != nil {
		t.Fatalf("SaveDefer empty slug: redis=%v engine=%v", rErr, eErr)
	}
	dOver := statev2.Defer{FnSlug: "app-fn", HashedID: "d-over", ScheduleStatus: enums.DeferStatusAfterRun, Input: over2M}
	rErr = redisSvc.SaveDefer(ctx, id1, dOver)
	eErr = engSvc.SaveDefer(ctx, id1, dOver)
	if !errors.Is(rErr, statev2.ErrDeferInputAggregateExceeded) || !errors.Is(eErr, statev2.ErrDeferInputAggregateExceeded) {
		t.Fatalf("SaveDefer over 4MiB: redis=%v engine=%v", rErr, eErr)
	}
	if rErr, eErr := redisSvc.SetDeferStatus(ctx, id1, "d1", enums.DeferStatusAborted), engSvc.SetDeferStatus(ctx, id1, "d1", enums.DeferStatusAborted); rErr != nil || eErr != nil {
		t.Fatalf("SetDeferStatus Aborted: redis=%v engine=%v", rErr, eErr)
	}
	if rErr, eErr := redisSvc.SaveRejectedDefer(ctx, id1, "app-fn", "d-rej"), engSvc.SaveRejectedDefer(ctx, id1, "app-fn", "d-rej"); rErr != nil || eErr != nil {
		t.Fatalf("SaveRejectedDefer: redis=%v engine=%v", rErr, eErr)
	}
	assertFullRunParity(t, "after-Defers", id1)

	// 5. Inbox: escaped "inngest\/inbox", Batch(Max/Drain/Unread), ParallelCoalesceKey, TimeoutInboxWait, CloseInbox, DeleteInboxWait.
	escMsg := statev2.InboxMessage{StepID: "im-esc", Inbox: "ibx-a", Value: []byte(`{"inngest\/inbox":"ibx-a","v":1}`)}
	rW, rErr := redisSvc.SaveInboxMessage(ctx, id1, escMsg)
	eW, eErr := engSvc.SaveInboxMessage(ctx, id1, escMsg)
	if rErr != nil || eErr != nil || !reflect.DeepEqual(rW, eW) {
		t.Fatalf("SaveInboxMessage escaped: redis=(%+v,%v) engine=(%+v,%v)", rW, rErr, eW, eErr)
	}
	_ = redisSvc.SavePending(ctx, id1, []string{"w1", "w-batch", "w-close"})
	_ = engSvc.SavePending(ctx, id1, []string{"w1", "w-batch", "w-close"})
	w1 := statev2.InboxWait{ID: "w1", Inbox: "ibx-a", ParallelCoalesceKey: "pck-a"}
	rW, rErr = redisSvc.RecordInboxWait(ctx, id1, w1)
	eW, eErr = engSvc.RecordInboxWait(ctx, id1, w1)
	if rErr != nil || eErr != nil || !reflect.DeepEqual(rW, eW) {
		t.Fatalf("RecordInboxWait w1: redis=(%+v,%v) engine=(%+v,%v)", rW, rErr, eW, eErr)
	}
	// Lost-response retry with ParallelCoalesceKey returns Answered, not Ended.
	rW, rErr = redisSvc.RecordInboxWait(ctx, id1, w1)
	eW, eErr = engSvc.RecordInboxWait(ctx, id1, w1)
	if rErr != nil || eErr != nil || !reflect.DeepEqual(rW, eW) {
		t.Fatalf("RecordInboxWait w1 retry: redis=(%+v,%v) engine=(%+v,%v)", rW, rErr, eW, eErr)
	}
	_ = redisSvc.DeleteInboxWait(ctx, id1, "ibx-a", "w1")
	_ = engSvc.DeleteInboxWait(ctx, id1, "ibx-a", "w1")
	// Retry after DeleteInboxWait returns Ended: true.
	rW, rErr = redisSvc.RecordInboxWait(ctx, id1, w1)
	eW, eErr = engSvc.RecordInboxWait(ctx, id1, w1)
	if rErr != nil || eErr != nil || !reflect.DeepEqual(rW, eW) {
		t.Fatalf("RecordInboxWait w1 ended: redis=(%+v,%v) engine=(%+v,%v)", rW, rErr, eW, eErr)
	}
	// Batch Drain + Unread
	maxOne := 1
	wBatch := statev2.InboxWait{ID: "w-batch", Inbox: "ibx-a", Batch: &statev2.InboxBatch{Max: &maxOne, Drain: true, Unread: true}}
	rW, rErr = redisSvc.RecordInboxWait(ctx, id1, wBatch)
	eW, eErr = engSvc.RecordInboxWait(ctx, id1, wBatch)
	if rErr != nil || eErr != nil || !reflect.DeepEqual(rW, eW) {
		t.Fatalf("RecordInboxWait batch: redis=(%+v,%v) engine=(%+v,%v)", rW, rErr, eW, eErr)
	}
	// TimeoutInboxWait + CloseInbox
	wT := statev2.InboxWait{ID: "w-timeout", Inbox: "ibx-t"}
	_, _ = redisSvc.RecordInboxWait(ctx, id1, wT)
	_, _ = engSvc.RecordInboxWait(ctx, id1, wT)
	rW, rErr = redisSvc.TimeoutInboxWait(ctx, id1, "ibx-t", "w-timeout", []byte(`null`))
	eW, eErr = engSvc.TimeoutInboxWait(ctx, id1, "ibx-t", "w-timeout", []byte(`null`))
	if rErr != nil || eErr != nil || !reflect.DeepEqual(rW, eW) {
		t.Fatalf("TimeoutInboxWait: redis=(%+v,%v) engine=(%+v,%v)", rW, rErr, eW, eErr)
	}
	rW, rHP, rErr = redisSvc.CloseInbox(ctx, id1, statev2.InboxClose{StepID: "w-close", Inbox: "ibx-a"})
	eW, eHP, eErr = engSvc.CloseInbox(ctx, id1, statev2.InboxClose{StepID: "w-close", Inbox: "ibx-a"})
	if rErr != nil || eErr != nil || rHP != eHP || !reflect.DeepEqual(rW, eW) {
		t.Fatalf("CloseInbox: redis=(%+v,%v,%v) engine=(%+v,%v,%v)", rW, rHP, rErr, eW, eHP, eErr)
	}
	assertFullRunParity(t, "after-Inbox", id1)

	// 6. Migrate in-place preserving pre-existing idempotency key "direct-parity-k1".
	srcMD, _ := engSvc.LoadMetadata(ctx, id1)
	srcEvts, _ := engSvc.LoadEvents(ctx, id1)
	srcSteps, _ := engSvc.LoadSteps(ctx, id1)
	srcStack, _ := engSvc.LoadStack(ctx, id1)
	srcPend, _ := engSvc.LoadPending(ctx, id1)
	srcDef, _ := engSvc.LoadDefers(ctx, id1)
	srcIW, _ := engSvc.LoadInboxWaits(ctx, id1)

	migMD := srcMD
	migMD.Config.Idempotency = "direct-parity-k2"
	mig := statev2.MigrateState{
		Metadata:     migMD,
		Events:       srcEvts,
		Steps:        srcSteps,
		Stack:        srcStack,
		PendingSteps: srcPend,
		Defers:       srcDef,
		InboxWaits:   srcIW,
	}
	if rErr, eErr := redisSvc.Migrate(ctx, mig), engSvc.Migrate(ctx, mig); rErr != nil || eErr != nil {
		t.Fatalf("Migrate: redis=%v engine=%v", rErr, eErr)
	}
	assertFullRunParity(t, "after-Migrate", id1)

	// Create(r2, "direct-parity-k1") MUST still return ErrIdentifierExists with id1.RunID on BOTH!
	id2 := id1
	id2.RunID = rng.NewULID(uint64(clock.NowMS()) + 2)
	csOldKey := cs1
	csOldKey.Metadata.ID = id2
	rDup2, rErr := redisSvc.Create(ctx, csOldKey)
	eDup2, eErr := engSvc.Create(ctx, csOldKey)
	if !errors.Is(rErr, state.ErrIdentifierExists) || !errors.Is(eErr, state.ErrIdentifierExists) ||
		rDup2.Metadata.ID.RunID != id1.RunID || eDup2.Metadata.ID.RunID != id1.RunID {
		t.Fatalf("Create after Migrate(K->K2): redis=(%v,%v) engine=(%v,%v), want (%v, ErrIdentifierExists)",
			rDup2.Metadata.ID.RunID, rErr, eDup2.Metadata.ID.RunID, eErr, id1.RunID)
	}

	// 7. ClaimFinalization (no-op on statestore) + LookupIdempotency + Delete parity.
	finMD := statev2.Metadata{ID: id1, Config: statev2.Config{Idempotency: "fin-direct-k"}}
	rC1, _, rErr := statev2.TryClaimFinalization(ctx, redisSvc, finMD)
	eC1, _, eErr := statev2.TryClaimFinalization(ctx, engSvc, finMD)
	if rErr != nil || eErr != nil || !rC1.Claimed() || !eC1.Claimed() {
		t.Fatalf("ClaimFinalization 1: redis=(%v,%v) engine=(%v,%v)", rC1.Claimed(), rErr, eC1.Claimed(), eErr)
	}
	rC2, _, _ := statev2.TryClaimFinalization(ctx, redisSvc, finMD)
	eC2, _, _ := statev2.TryClaimFinalization(ctx, engSvc, finMD)
	if rC2.Claimed() || !eC2.Claimed() {
		t.Fatalf("ClaimFinalization dup: redis=%v (want false) engine=%v (want true no-op)", rC2.Claimed(), eC2.Claimed())
	}
	_ = rC1.Release(ctx)
	_ = eC1.Release(ctx)

	rIdem, rErr := redisSvc.LookupIdempotency(ctx, id1, "direct-parity-k1")
	eIdem, eErr := engSvc.LookupIdempotency(ctx, id1, "direct-parity-k1")
	if rErr != nil || eErr != nil || !reflect.DeepEqual(rIdem, eIdem) {
		t.Fatalf("LookupIdempotency live: redis=(%+v,%v) engine=(%+v,%v)", rIdem, rErr, eIdem, eErr)
	}

	if rErr, eErr := redisSvc.Delete(ctx, id1), engSvc.Delete(ctx, id1); rErr != nil || eErr != nil {
		t.Fatalf("Delete: redis=%v engine=%v", rErr, eErr)
	}
	if err := sim.VerifyConservation(eng); err != nil {
		t.Fatalf("VerifyConservation: %v", err)
	}
}

// TestEngineFullFieldRoundTrip populates EVERY field of Metadata.Config,
// InboxWait, and Defer (including 64-bit ints and enum values > 255) and
// verifies exact field-by-field equality after both Create+mutations and Migrate.
func TestEngineFullFieldRoundTrip(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 10, 1, 8, 30, 15, 123_000_000, time.UTC))
	rng := sim.NewRand(10001)
	eng, err := engine.New(
		engine.WithClock(clock),
		engine.WithArenaBytes(32<<20),
		engine.WithPoisonOnFree(true),
		engine.WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer func() { _ = eng.Close() }()
	engSvc := statestore.NewEngineService(eng)

	id := statev2.ID{
		RunID:      rng.NewULID(uint64(clock.NowMS())),
		FunctionID: rng.NewUUID(),
		Tenant: statev2.Tenant{
			AppID:     rng.NewUUID(),
			EnvID:     rng.NewUUID(),
			AccountID: rng.NewUUID(),
		},
	}

	var fnVer, reqVer, maxAtt, batchMax int
	if strconv.IntSize >= 64 {
		base := int(uint64(1) << 31)
		fnVer = base + 5
		reqVer = base + 7
		maxAtt = base + 9
		batchMax = base + 11
	} else {
		fnVer = 1005
		reqVer = 1007
		maxAtt = 1009
		batchMax = 1011
	}

	batchID := rng.NewULID(uint64(clock.NowMS()))
	origRunID := rng.NewULID(uint64(clock.NowMS()) - 1000)
	replayID := rng.NewUUID()
	prio := int64(-9876543210)
	evtIDs := []ulid.ULID{
		rng.NewULID(uint64(clock.NowMS()) - 3),
		rng.NewULID(uint64(clock.NowMS()) - 2),
		rng.NewULID(uint64(clock.NowMS()) - 1),
	}
	startedAt := clock.Now().Add(-5 * time.Second).Truncate(time.Millisecond)
	scheduledAt := clock.Now().Add(-10 * time.Second).Truncate(time.Millisecond)
	ccks := []statev2.CustomConcurrency{
		{Key: "acct:user-1", Hash: "hash-a", Limit: 5},
		{Key: "acct:plan-pro", Hash: "hash-b", Limit: 20},
	}
	sems := []constraintapi.Semaphore{
		{ID: "sem-alpha", Weight: 3},
		{ID: "sem-beta", Weight: 7},
	}
	cfgCtx := map[string]any{
		"env":    "prod",
		"nested": map[string]any{"k": "v", "num": float64(42)},
	}

	wantCfg := *statev2.InitConfig(&statev2.Config{
		FunctionVersion:       fnVer,
		SpanID:                "0123456789abcdef",
		EventIDs:              evtIDs,
		BatchID:               &batchID,
		ReplayID:              &replayID,
		OriginalRunID:         &origRunID,
		PriorityFactor:        &prio,
		CustomConcurrencyKeys: ccks,
		Semaphores:            sems,
		Context:               cfgCtx,
		RequestVersion:        reqVer,
		Idempotency:           "full-roundtrip-idem",
		StartedAt:             startedAt,
		ScheduledAt:           scheduledAt,
		HasAI:                 true,
		ForceStepPlan:         true,
	})

	created, err := engSvc.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:      id,
			Config:  wantCfg,
			Metrics: statev2.RunMetrics{MetadataSize: 512},
		},
		Events: []json.RawMessage{
			json.RawMessage(`{"name":"full/evt","seq":1}`),
			json.RawMessage(`{"name":"full/evt","seq":2}`),
		},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	wantWait := statev2.InboxWait{
		ID:                  "wait-full",
		Inbox:               "ibx-full",
		Seen:                "seen-step-0",
		Incoming:            "incoming-expr",
		GroupID:             "grp-42",
		Timer:               true,
		ParallelMode:        enums.ParallelMode(257),
		ParallelCoalesceKey: "pck-full",
		MaxAttempts:         &maxAtt,
		Batch: &statev2.InboxBatch{
			Max:    &batchMax,
			Drain:  true,
			Unread: true,
		},
	}
	if err := engSvc.SavePending(ctx, id, []string{"wait-full", "other-pend"}); err != nil {
		t.Fatalf("SavePending: %v", err)
	}
	if _, err := engSvc.RecordInboxWait(ctx, id, wantWait); err != nil {
		t.Fatalf("RecordInboxWait: %v", err)
	}

	wantDefer := statev2.Defer{
		FnSlug:         "app-full-fn",
		HashedID:       "def-full-255",
		ScheduleStatus: enums.DeferStatus(255),
		Input:          json.RawMessage(`{"payload":"defer-input","n":255}`),
		Meta:           json.RawMessage(`{"trace":"abc","depth":3}`),
	}
	if err := engSvc.SaveDefer(ctx, id, wantDefer); err != nil {
		t.Fatalf("SaveDefer: %v", err)
	}

	assertRunFields := func(label string, targetID statev2.ID, expectIdem string) {
		t.Helper()
		md, err := engSvc.LoadMetadata(ctx, targetID)
		if err != nil {
			t.Fatalf("%s LoadMetadata: %v", label, err)
		}
		if md.ID != targetID {
			t.Fatalf("%s ID = %+v, want %+v", label, md.ID, targetID)
		}
		got := md.Config
		if got.FunctionVersion != fnVer ||
			got.RequestVersion != reqVer ||
			got.SpanID != wantCfg.SpanID ||
			got.Idempotency != expectIdem ||
			got.HasAI != wantCfg.HasAI ||
			got.ForceStepPlan != wantCfg.ForceStepPlan ||
			!got.StartedAt.Equal(startedAt) ||
			!got.ScheduledAt.Equal(scheduledAt) ||
			!reflect.DeepEqual(got.EventIDs, evtIDs) ||
			got.BatchID == nil || *got.BatchID != batchID ||
			got.ReplayID == nil || *got.ReplayID != replayID ||
			got.OriginalRunID == nil || *got.OriginalRunID != origRunID ||
			got.PriorityFactor == nil || *got.PriorityFactor != prio ||
			!reflect.DeepEqual(got.CustomConcurrencyKeys, ccks) ||
			!reflect.DeepEqual(got.Semaphores, sems) ||
			!reflect.DeepEqual(got.Context, cfgCtx) {
			t.Fatalf("%s Config mismatch:\ngot  = %+v\nwant = %+v", label, got, wantCfg)
		}

		iw, err := engSvc.LoadInboxWaits(ctx, targetID)
		if err != nil {
			t.Fatalf("%s LoadInboxWaits: %v", label, err)
		}
		if len(iw.Waits) != 1 || !reflect.DeepEqual(iw.Waits[0], wantWait) {
			t.Fatalf("%s InboxWait mismatch:\ngot  = %+v\nwant = %+v", label, iw.Waits, wantWait)
		}

		defs, err := engSvc.LoadDefers(ctx, targetID)
		if err != nil {
			t.Fatalf("%s LoadDefers: %v", label, err)
		}
		gotDef, ok := defs[wantDefer.HashedID]
		if !ok || !reflect.DeepEqual(gotDef, wantDefer) {
			t.Fatalf("%s Defer mismatch:\ngot  = %+v\nwant = %+v", label, gotDef, wantDefer)
		}
		dm, err := engSvc.LoadDefersMeta(ctx, targetID)
		if err != nil {
			t.Fatalf("%s LoadDefersMeta: %v", label, err)
		}
		if dm[wantDefer.HashedID].ScheduleStatus != enums.DeferStatus(255) ||
			!bytes.Equal(dm[wantDefer.HashedID].Meta, wantDefer.Meta) {
			t.Fatalf("%s DeferMeta mismatch: %+v", label, dm[wantDefer.HashedID])
		}
	}

	if created.Metadata.Config.FunctionVersion != fnVer || created.Metadata.Config.RequestVersion != reqVer {
		t.Fatalf("Create returned wrong 64-bit versions: %+v", created.Metadata.Config)
	}
	assertRunFields("after-Create", id, wantCfg.Idempotency)

	// Migrate full snapshot into a brand-new RunID and verify identical field-by-field equality.
	srcState, err := engSvc.LoadState(ctx, id)
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	srcStack, _ := engSvc.LoadStack(ctx, id)
	srcPend, _ := engSvc.LoadPending(ctx, id)
	srcDefs, _ := engSvc.LoadDefers(ctx, id)
	srcIW, _ := engSvc.LoadInboxWaits(ctx, id)

	migID := statev2.ID{
		RunID:      rng.NewULID(uint64(clock.NowMS()) + 50),
		FunctionID: id.FunctionID,
		Tenant:     id.Tenant,
	}
	migMD := srcState.Metadata
	migMD.ID = migID
	migMD.Config.Idempotency = "full-roundtrip-migrated"
	if err := engSvc.Migrate(ctx, statev2.MigrateState{
		Metadata:     migMD,
		Events:       srcState.Events,
		Steps:        srcState.Steps,
		Stack:        srcStack,
		PendingSteps: srcPend,
		Defers:       srcDefs,
		InboxWaits:   srcIW,
	}); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	assertRunFields("after-Migrate", migID, "full-roundtrip-migrated")

	if err := engSvc.Delete(ctx, id); err != nil {
		t.Fatalf("Delete id: %v", err)
	}
	if err := engSvc.Delete(ctx, migID); err != nil {
		t.Fatalf("Delete migID: %v", err)
	}
	if err := sim.VerifyConservation(eng); err != nil {
		t.Fatalf("VerifyConservation: %v", err)
	}
}

// TestEngineEventsNormalizationAndNilCases verifies byte-for-byte parity with
// production redis_state.MustRunServiceV2 on unsorted keys, floats (1.0),
// huge numbers, Events: nil, and invalid nil/empty event elements.
func TestEngineEventsNormalizationAndNilCases(t *testing.T) {
	ctx := context.Background()
	clock := sim.NewSimClock(time.Date(2026, 10, 4, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(10004)

	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis.Run: %v", err)
	}
	t.Cleanup(mr.Close)
	rc, err := rueidis.NewClient(rueidis.ClientOption{
		InitAddress:  []string{mr.Addr()},
		DisableCache: true,
	})
	if err != nil {
		t.Fatalf("rueidis.NewClient: %v", err)
	}
	t.Cleanup(rc.Close)

	unsharded := redis_state.NewUnshardedClient(rc, redis_state.StateDefaultKey, redis_state.QueueDefaultKey)
	sharded := redis_state.NewShardedClient(redis_state.ShardedClientOpts{
		UnshardedClient:        unsharded,
		FunctionRunStateClient: rc,
		BatchClient:            rc,
		StateDefaultKey:        redis_state.StateDefaultKey,
		QueueDefaultKey:        redis_state.QueueDefaultKey,
		FnRunIsSharded:         redis_state.AlwaysShardOnRun,
	})
	mgr, err := redis_state.New(ctx, redis_state.WithShardedClient(sharded))
	if err != nil {
		t.Fatalf("redis_state.New: %v", err)
	}
	redisSvc := redis_state.MustRunServiceV2(mgr)

	eng, err := engine.New(
		engine.WithClock(clock),
		engine.WithArenaBytes(16<<20),
		engine.WithPoisonOnFree(true),
		engine.WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	engSvc := statestore.NewEngineService(eng)

	newID := func() statev2.ID {
		return statev2.ID{
			RunID:      rng.NewULID(uint64(clock.NowMS())),
			FunctionID: rng.NewUUID(),
			Tenant:     statev2.Tenant{AppID: rng.NewUUID(), EnvID: rng.NewUUID(), AccountID: rng.NewUUID()},
		}
	}

	// 1. Unsorted keys + whitespace + 1.0 + huge float: Engine preserves raw JSON
	// verbatim on the zero-copy hot path while matching Redis semantically, and
	// computes EventSize/StateSize directly from the stored raw payload bytes.
	id1 := newID()
	trickyEvent := json.RawMessage(`{
		"z": 1.0,
		"huge": 123456789012345678901234567890,
		"nested": { "b": 2.0, "a": "x<y>&z" },
		"a": "first"
	}`)
	cs1 := statev2.CreateState{
		Metadata: statev2.Metadata{
			ID: id1,
			Config: *statev2.InitConfig(&statev2.Config{
				FunctionVersion: 1,
				RequestVersion:  consts.RequestVersionUnknown,
				ScheduledAt:     clock.Now(),
			}),
		},
		Events: []json.RawMessage{trickyEvent},
	}
	_, rErr := redisSvc.Create(ctx, cs1)
	eSt1, eErr := engSvc.Create(ctx, cs1)
	if rErr != nil || eErr != nil {
		t.Fatalf("Create tricky event: redis=%v engine=%v", rErr, eErr)
	}
	rEvts1, _ := redisSvc.LoadEvents(ctx, id1)
	eEvts1, _ := engSvc.LoadEvents(ctx, id1)
	if len(rEvts1) != 1 || len(eEvts1) != 1 {
		t.Fatalf("LoadEvents count mismatch: redis=%d engine=%d", len(rEvts1), len(eEvts1))
	}
	if !bytes.Equal(eEvts1[0], trickyEvent) || !bytes.Equal(eSt1.Events[0], trickyEvent) {
		t.Fatalf("Engine did not preserve valid raw event verbatim:\ngot  = %s\nwant = %s", eEvts1[0], trickyEvent)
	}
	var rVal, eVal any
	if err := json.Unmarshal(rEvts1[0], &rVal); err != nil {
		t.Fatalf("unmarshal redis event: %v", err)
	}
	if err := json.Unmarshal(eEvts1[0], &eVal); err != nil {
		t.Fatalf("unmarshal engine event: %v", err)
	}
	if !reflect.DeepEqual(rVal, eVal) {
		t.Fatalf("LoadEvents JSON semantic mismatch:\nredis  = %s\nengine = %s", rEvts1[0], eEvts1[0])
	}
	wantRawEventSize := 2 + len(trickyEvent)
	eMD1, _ := engSvc.LoadMetadata(ctx, id1)
	if eMD1.Metrics.EventSize != wantRawEventSize || eMD1.Metrics.StateSize != wantRawEventSize ||
		eSt1.Metadata.Metrics.EventSize != wantRawEventSize || eSt1.Metadata.Metrics.StateSize != wantRawEventSize {
		t.Fatalf("Engine raw EventSize/StateSize mismatch: loaded=%+v created=%+v, want %d",
			eMD1.Metrics, eSt1.Metadata.Metrics, wantRawEventSize)
	}

	// 2. Events: nil loads as non-nil []json.RawMessage{} with EventSize == 2.
	idNil := newID()
	csNil := statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     idNil,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1}),
		},
		Events: nil,
	}
	rStNil, rErr := redisSvc.Create(ctx, csNil)
	eStNil, eErr := engSvc.Create(ctx, csNil)
	if rErr != nil || eErr != nil {
		t.Fatalf("Create(Events: nil): redis=%v engine=%v", rErr, eErr)
	}
	if eStNil.Metadata.Metrics.EventSize != 2 || rStNil.Metadata.Metrics.EventSize != 2 {
		t.Fatalf("EventSize(nil) redis=%d engine=%d, want 2", rStNil.Metadata.Metrics.EventSize, eStNil.Metadata.Metrics.EventSize)
	}
	eEvtsNil, err := engSvc.LoadEvents(ctx, idNil)
	if err != nil || eEvtsNil == nil || len(eEvtsNil) != 0 {
		t.Fatalf("LoadEvents(nil) = (%#v, %v), want non-nil empty slice", eEvtsNil, err)
	}

	// 3. Events: nil element, empty element, and invalid JSON are rejected with an error.
	idBad := newID()
	for _, badEvts := range [][]json.RawMessage{{nil}, {json.RawMessage{}}, {json.RawMessage(`{invalid`)}} {
		if _, err := engSvc.Create(ctx, statev2.CreateState{
			Metadata: statev2.Metadata{ID: idBad, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1})},
			Events:   badEvts,
		}); err == nil {
			t.Fatalf("Create(Events=%#v) = nil, want error", badEvts)
		}
		if err := engSvc.Migrate(ctx, statev2.MigrateState{
			Metadata: statev2.Metadata{ID: idBad, Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1})},
			Events:   badEvts,
		}); err == nil {
			t.Fatalf("Migrate(Events=%#v) = nil, want error", badEvts)
		}
	}

	_ = engSvc.Delete(ctx, id1)
	_ = engSvc.Delete(ctx, idNil)
	if err := sim.VerifyConservation(eng); err != nil {
		t.Fatalf("VerifyConservation: %v", err)
	}
}

// TestEngineVsRedisDirectFuzz runs a multi-seed (3 seeds x 250 ops) direct
// Engine-adapter vs redis_state.MustRunServiceV2 (miniredis) differential fuzzer
// with realistic multi-key JSON payloads.
func TestEngineVsRedisDirectFuzz(t *testing.T) {
	seeds := []uint64{101, 20260401, 0xFEEDFACE}
	for _, seed := range seeds {
		seed := seed
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			ctx := context.Background()
			clock := sim.NewSimClock(time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC))
			rng := sim.NewRand(seed)

			mr, err := miniredis.Run()
			if err != nil {
				t.Fatalf("miniredis.Run: %v", err)
			}
			t.Cleanup(mr.Close)
			clock.OnAdvance(func(d time.Duration) {
				mr.FastForward(d)
			})

			rc, err := rueidis.NewClient(rueidis.ClientOption{
				InitAddress:  []string{mr.Addr()},
				DisableCache: true,
			})
			if err != nil {
				t.Fatalf("rueidis.NewClient: %v", err)
			}
			t.Cleanup(rc.Close)

			unsharded := redis_state.NewUnshardedClient(rc, redis_state.StateDefaultKey, redis_state.QueueDefaultKey)
			sharded := redis_state.NewShardedClient(redis_state.ShardedClientOpts{
				UnshardedClient:        unsharded,
				FunctionRunStateClient: rc,
				BatchClient:            rc,
				StateDefaultKey:        redis_state.StateDefaultKey,
				QueueDefaultKey:        redis_state.QueueDefaultKey,
				FnRunIsSharded:         redis_state.AlwaysShardOnRun,
			})
			mgr, err := redis_state.New(ctx, redis_state.WithShardedClient(sharded))
			if err != nil {
				t.Fatalf("redis_state.New: %v", err)
			}
			redisSvc := redis_state.MustRunServiceV2(mgr)
			redisInc := redisSvc.(statev2.MetadataSizeIncrementer)

			emb, err := cluster.NewEmbedded(ctx, cluster.EmbeddedConfig{
				KeyTTL: 24 * time.Hour,
				Clock:  clock,
				EngineOpts: []engine.Option{
					engine.WithArenaBytes(32 << 20),
					engine.WithMaxRuns(1024),
					engine.WithPoisonOnFree(true),
				},
			})
			if err != nil {
				t.Fatalf("cluster.NewEmbedded: %v", err)
			}
			t.Cleanup(func() { _ = emb.Close() })
			eng := emb.RunEngine()
			engSvc := statestore.New(emb.Client())

			acct := rng.NewUUID()
			env := rng.NewUUID()
			app := rng.NewUUID()
			fn1 := rng.NewUUID()
			fn2 := rng.NewUUID()

			type tracked struct {
				id       statev2.ID
				idemKey  string
				live     bool
				stepIDs  []string
				waitIDs  []string
				inboxIDs []string
				deferIDs []string
			}
			type claimPair struct {
				r statev2.FinalizationClaim
				e statev2.FinalizationClaim
			}

			var pool []*tracked
			var migrated []*tracked
			var claims []claimPair
			stepSeq := 0

			sameErr := func(a, b error) bool {
				if a == nil && b == nil {
					return true
				}
				if a == nil || b == nil {
					return false
				}
				for _, target := range []error{
					statev2.ErrRunNotFound,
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
					if errors.Is(a, target) != errors.Is(b, target) {
						return false
					}
				}
				return true
			}

			assertRunParity := func(op int, label string, id statev2.ID) {
				t.Helper()
				rEx, rErr := redisSvc.Exists(ctx, id)
				eEx, eErr := engSvc.Exists(ctx, id)
				if !sameErr(rErr, eErr) || rEx != eEx {
					t.Fatalf("seed=%d op=%d %s Exists mismatch: redis=(%v,%v) engine=(%v,%v)", seed, op, label, rEx, rErr, eEx, eErr)
				}
				if !rEx {
					return
				}

				rMD, rErr := redisSvc.LoadMetadata(ctx, id)
				eMD, eErr := engSvc.LoadMetadata(ctx, id)
				if !sameErr(rErr, eErr) {
					t.Fatalf("seed=%d op=%d %s LoadMetadata err: redis=%v engine=%v", seed, op, label, rErr, eErr)
				}
				if rErr == nil {
					if rMD.ID != eMD.ID ||
						rMD.Config.FunctionVersion != eMD.Config.FunctionVersion ||
						rMD.Config.RequestVersion != eMD.Config.RequestVersion ||
						rMD.Config.HasAI != eMD.Config.HasAI ||
						rMD.Config.ForceStepPlan != eMD.Config.ForceStepPlan ||
						rMD.Config.Idempotency != eMD.Config.Idempotency ||
						!rMD.Config.StartedAt.Equal(eMD.Config.StartedAt) ||
						!rMD.Config.ScheduledAt.Equal(eMD.Config.ScheduledAt) ||
						!reflect.DeepEqual(rMD.Config.EventIDs, eMD.Config.EventIDs) ||
						!reflect.DeepEqual(rMD.Config.CustomConcurrencyKeys, eMD.Config.CustomConcurrencyKeys) ||
						rMD.Metrics.StepCount != eMD.Metrics.StepCount ||
						rMD.Metrics.MetadataSize != eMD.Metrics.MetadataSize ||
						!reflect.DeepEqual(rMD.Stack, eMD.Stack) {
						t.Fatalf("seed=%d op=%d %s LoadMetadata mismatch:\nredis  = %+v\nengine = %+v", seed, op, label, rMD, eMD)
					}
					if (rMD.Metrics.StateSize - rMD.Metrics.EventSize) != (eMD.Metrics.StateSize - eMD.Metrics.EventSize) {
						t.Fatalf("seed=%d op=%d %s step StateSize mismatch: redis=(state=%d,evt=%d) engine=(state=%d,evt=%d)",
							seed, op, label, rMD.Metrics.StateSize, rMD.Metrics.EventSize, eMD.Metrics.StateSize, eMD.Metrics.EventSize)
					}
				}

				rEvts, rErr := redisSvc.LoadEvents(ctx, id)
				eEvts, eErr := engSvc.LoadEvents(ctx, id)
				if !sameErr(rErr, eErr) || len(rEvts) != len(eEvts) {
					t.Fatalf("seed=%d op=%d %s LoadEvents mismatch: redis=(%d,%v) engine=(%d,%v)", seed, op, label, len(rEvts), rErr, len(eEvts), eErr)
				}
				for i := range rEvts {
					var rv, ev any
					if err := json.Unmarshal(rEvts[i], &rv); err != nil {
						t.Fatalf("seed=%d op=%d %s unmarshal redis event[%d]: %v", seed, op, label, i, err)
					}
					if err := json.Unmarshal(eEvts[i], &ev); err != nil {
						t.Fatalf("seed=%d op=%d %s unmarshal engine event[%d]: %v", seed, op, label, i, err)
					}
					if !reflect.DeepEqual(rv, ev) {
						t.Fatalf("seed=%d op=%d %s LoadEvents[%d] semantic mismatch:\nredis  = %s\nengine = %s", seed, op, label, i, rEvts[i], eEvts[i])
					}
				}

				rSteps, _ := redisSvc.LoadSteps(ctx, id)
				eSteps, _ := engSvc.LoadSteps(ctx, id)
				if len(rSteps) != len(eSteps) {
					t.Fatalf("seed=%d op=%d %s LoadSteps len: redis=%d engine=%d", seed, op, label, len(rSteps), len(eSteps))
				}
				for k, rv := range rSteps {
					ev, ok := eSteps[k]
					if !ok || !bytes.Equal(rv, ev) {
						t.Fatalf("seed=%d op=%d %s LoadSteps[%s] mismatch: redis=%q engine=%q", seed, op, label, k, rv, ev)
					}
				}

				rStack, _ := redisSvc.LoadStack(ctx, id)
				eStack, _ := engSvc.LoadStack(ctx, id)
				if !reflect.DeepEqual(rStack, eStack) {
					t.Fatalf("seed=%d op=%d %s LoadStack: redis=%v engine=%v", seed, op, label, rStack, eStack)
				}

				rPend, _ := redisSvc.LoadPending(ctx, id)
				ePend, _ := engSvc.LoadPending(ctx, id)
				sort.Strings(rPend)
				sort.Strings(ePend)
				if !reflect.DeepEqual(rPend, ePend) {
					t.Fatalf("seed=%d op=%d %s LoadPending: redis=%v engine=%v", seed, op, label, rPend, ePend)
				}

				rDef, _ := redisSvc.LoadDefers(ctx, id)
				eDef, _ := engSvc.LoadDefers(ctx, id)
				if len(rDef) != len(eDef) {
					t.Fatalf("seed=%d op=%d %s LoadDefers len: redis=%d engine=%d", seed, op, label, len(rDef), len(eDef))
				}
				for k, rd := range rDef {
					ed, ok := eDef[k]
					if !ok || rd.FnSlug != ed.FnSlug || rd.HashedID != ed.HashedID || rd.ScheduleStatus != ed.ScheduleStatus ||
						!bytes.Equal(rd.Input, ed.Input) || !bytes.Equal(rd.Meta, ed.Meta) {
						t.Fatalf("seed=%d op=%d %s LoadDefers[%s] mismatch: redis=%+v engine=%+v", seed, op, label, k, rd, ed)
					}
				}

				rIW, _ := redisSvc.LoadInboxWaits(ctx, id)
				eIW, _ := engSvc.LoadInboxWaits(ctx, id)
				sort.Slice(rIW.Waits, func(i, j int) bool { return rIW.Waits[i].Inbox < rIW.Waits[j].Inbox })
				sort.Slice(eIW.Waits, func(i, j int) bool { return eIW.Waits[i].Inbox < eIW.Waits[j].Inbox })
				sort.Strings(rIW.Closed)
				sort.Strings(eIW.Closed)
				sort.Slice(rIW.Answered, func(i, j int) bool {
					if rIW.Answered[i].Inbox != rIW.Answered[j].Inbox {
						return rIW.Answered[i].Inbox < rIW.Answered[j].Inbox
					}
					return rIW.Answered[i].WaitID < rIW.Answered[j].WaitID
				})
				sort.Slice(eIW.Answered, func(i, j int) bool {
					if eIW.Answered[i].Inbox != eIW.Answered[j].Inbox {
						return eIW.Answered[i].Inbox < eIW.Answered[j].Inbox
					}
					return eIW.Answered[i].WaitID < eIW.Answered[j].WaitID
				})
				if !reflect.DeepEqual(rIW, eIW) {
					t.Fatalf("seed=%d op=%d %s LoadInboxWaits mismatch:\nredis  = %+v\nengine = %+v", seed, op, label, rIW, eIW)
				}
			}

			const ops = 250
			for op := 0; op < ops; op++ {
				if rng.Chance(0.03) {
					clock.Advance(25 * time.Hour)
				} else {
					clock.Advance(rng.DurationRange(time.Millisecond, 500*time.Millisecond))
				}

				roll := rng.IntN(100)
				switch {
				case len(pool) == 0 || (len(pool) < 12 && roll < 16):
					id := statev2.ID{
						RunID:      rng.NewULID(uint64(clock.NowMS())),
						FunctionID: fn1,
						Tenant:     statev2.Tenant{AppID: app, EnvID: env, AccountID: acct},
					}
					idem := ""
					if rng.Chance(0.65) {
						idem = fmt.Sprintf("rf-k-%d", rng.IntN(10))
					}
					eids := []ulid.ULID{rng.NewULID(uint64(clock.NowMS()))}
					if rng.Chance(0.4) {
						eids = append(eids, rng.NewULID(uint64(clock.NowMS())+1))
					}
					var ccks []statev2.CustomConcurrency
					if rng.Chance(0.4) {
						ccks = []statev2.CustomConcurrency{{Key: "k1", Hash: "h1", Limit: 3}}
					}
					rawEvt := json.RawMessage(fmt.Sprintf("{\n  \"z\": 1.0,\n  \"nested\": {\"b\": %d.0, \"a\": \"ok\"},\n  \"a\": %d\n}", op, op))
					cs := statev2.CreateState{
						Metadata: statev2.Metadata{
							ID: id,
							Config: *statev2.InitConfig(&statev2.Config{
								FunctionVersion:       1 + op%3,
								RequestVersion:        consts.RequestVersionUnknown,
								ScheduledAt:           clock.Now(),
								Idempotency:           idem,
								EventIDs:              eids,
								CustomConcurrencyKeys: ccks,
							}),
						},
						Events: []json.RawMessage{rawEvt},
					}
					rSt, rErr := redisSvc.Create(ctx, cs)
					eSt, eErr := engSvc.Create(ctx, cs)
					if !sameErr(rErr, eErr) || rSt.Metadata.ID.RunID != eSt.Metadata.ID.RunID {
						t.Fatalf("seed=%d op=%d Create mismatch: redis=(%v,%v) engine=(%v,%v)",
							seed, op, rSt.Metadata.ID.RunID, rErr, eSt.Metadata.ID.RunID, eErr)
					}
					if rErr == nil {
						pool = append(pool, &tracked{id: id, idemKey: idem, live: true})
						assertRunParity(op, "Create", id)
					}

				case roll < 32:
					r := pool[rng.IntN(len(pool))]
					var sid string
					var payload []byte
					if len(r.stepIDs) > 0 && rng.Chance(0.35) {
						sid = r.stepIDs[rng.IntN(len(r.stepIDs))]
						if rng.Chance(0.6) {
							ex, _ := engSvc.LoadStepsWithIDs(ctx, r.id, []string{sid})
							payload = ex[sid]
						}
					}
					if sid == "" {
						stepSeq++
						sid = fmt.Sprintf("st-%d", stepSeq)
					}
					if payload == nil {
						payload = []byte(fmt.Sprintf(`{"v":%d,"nested":{"k":"val"}}`, op))
					}
					sCtx := ctx
					if rng.Chance(0.25) {
						d := rng.IntN(64) + 1
						sCtx = state.WithMetadataSizeDelta(ctx, d)
					}
					rHP, rErr := redisSvc.SaveStep(sCtx, r.id, sid, payload)
					eHP, eErr := engSvc.SaveStep(sCtx, r.id, sid, payload)
					if !sameErr(rErr, eErr) || rHP != eHP {
						t.Fatalf("seed=%d op=%d SaveStep(%s): redis=(%v,%v) engine=(%v,%v)", seed, op, sid, rHP, rErr, eHP, eErr)
					}
					if rErr == nil {
						r.stepIDs = append(r.stepIDs, sid)
					}

				case roll < 42:
					r := pool[rng.IntN(len(pool))]
					if !r.live {
						continue
					}
					pends := make([]string, rng.IntN(4))
					for i := range pends {
						if len(r.waitIDs) > 0 && rng.Chance(0.4) {
							pends[i] = r.waitIDs[rng.IntN(len(r.waitIDs))]
						} else {
							pends[i] = fmt.Sprintf("p-%d", rng.IntN(6))
						}
					}
					if rErr, eErr := redisSvc.SavePending(ctx, r.id, pends), engSvc.SavePending(ctx, r.id, pends); !sameErr(rErr, eErr) {
						t.Fatalf("seed=%d op=%d SavePending: redis=%v engine=%v", seed, op, rErr, eErr)
					}

				case roll < 50:
					r := pool[rng.IntN(len(pool))]
					mc := statev2.MutableConfig{
						StartedAt:      clock.Now(),
						RequestVersion: rng.IntN(5) - 1,
						ForceStepPlan:  rng.Chance(0.5),
						HasAI:          rng.Chance(0.4),
					}
					if rErr, eErr := redisSvc.UpdateMetadata(ctx, r.id, mc), engSvc.UpdateMetadata(ctx, r.id, mc); !sameErr(rErr, eErr) {
						t.Fatalf("seed=%d op=%d UpdateMetadata: redis=%v engine=%v", seed, op, rErr, eErr)
					}

				case roll < 58:
					r := pool[rng.IntN(len(pool))]
					if !r.live {
						continue
					}
					delta := rng.IntN(200) + 1
					if rng.Chance(0.35) {
						delta = -delta
					}
					if rErr, eErr := redisInc.IncrementMetadataSize(ctx, r.id, delta), engSvc.IncrementMetadataSize(ctx, r.id, delta); !sameErr(rErr, eErr) {
						t.Fatalf("seed=%d op=%d IncrementMetadataSize(%d): redis=%v engine=%v", seed, op, delta, rErr, eErr)
					}

				case roll < 66:
					r := pool[rng.IntN(len(pool))]
					if !r.live {
						continue
					}
					dk := fmt.Sprintf("p-%d", rng.IntN(4))
					if rng.Chance(0.15) {
						dk = ""
					}
					var data any
					switch rng.IntN(3) {
					case 0:
						data = nil
					case 1:
						data = []byte(fmt.Sprintf(`{"pause":%d}`, op%3))
					default:
						data = map[string]int{"pause": op % 3}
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
					rRes, rErr := redisSvc.ConsumePause(ctx, p, state.ConsumePauseOpts{Data: data})
					eRes, eErr := engSvc.ConsumePause(ctx, p, state.ConsumePauseOpts{Data: data})
					if !sameErr(rErr, eErr) || rRes != eRes {
						t.Fatalf("seed=%d op=%d ConsumePause: redis=(%+v,%v) engine=(%+v,%v)", seed, op, rRes, rErr, eRes, eErr)
					}

				case roll < 74:
					r := pool[rng.IntN(len(pool))]
					if !r.live {
						continue
					}
					hid := fmt.Sprintf("def-%d", rng.IntN(5))
					if rng.Chance(0.3) && len(r.deferIDs) > 0 {
						hid = r.deferIDs[rng.IntN(len(r.deferIDs))]
						st := enums.DeferStatusScheduled
						if rng.Chance(0.5) {
							st = enums.DeferStatusAborted
						}
						if rErr, eErr := redisSvc.SetDeferStatus(ctx, r.id, hid, st), engSvc.SetDeferStatus(ctx, r.id, hid, st); !sameErr(rErr, eErr) {
							t.Fatalf("seed=%d op=%d SetDeferStatus: redis=%v engine=%v", seed, op, rErr, eErr)
						}
					} else {
						d := statev2.Defer{
							FnSlug:         "app-fn",
							HashedID:       hid,
							ScheduleStatus: enums.DeferStatusAfterRun,
							Input:          json.RawMessage(fmt.Sprintf(`{"d":%d}`, op)),
							Meta:           json.RawMessage(`{"m":1}`),
						}
						rErr := redisSvc.SaveDefer(ctx, r.id, d)
						eErr := engSvc.SaveDefer(ctx, r.id, d)
						if !sameErr(rErr, eErr) {
							t.Fatalf("seed=%d op=%d SaveDefer: redis=%v engine=%v", seed, op, rErr, eErr)
						}
						if rErr == nil {
							r.deferIDs = append(r.deferIDs, hid)
						}
					}

				case roll < 86:
					r := pool[rng.IntN(len(pool))]
					if !r.live {
						continue
					}
					inbox := fmt.Sprintf("ibx-%d", rng.IntN(2))
					switch rng.IntN(3) {
					case 0:
						stepSeq++
						sid := fmt.Sprintf("im-%d", stepSeq)
						var val []byte
						if rng.Chance(0.35) {
							val = []byte(fmt.Sprintf(`{"inngest\/inbox":%q,"n":%d}`, inbox, stepSeq))
						} else {
							val = []byte(fmt.Sprintf(`{"inngest/inbox":%q,"n":%d}`, inbox, stepSeq))
						}
						msg := statev2.InboxMessage{StepID: sid, Inbox: inbox, Value: val}
						rW, rErr := redisSvc.SaveInboxMessage(ctx, r.id, msg)
						eW, eErr := engSvc.SaveInboxMessage(ctx, r.id, msg)
						if !sameErr(rErr, eErr) || !reflect.DeepEqual(rW, eW) {
							t.Fatalf("seed=%d op=%d SaveInboxMessage: redis=(%+v,%v) engine=(%+v,%v)", seed, op, rW, rErr, eW, eErr)
						}
						if rErr == nil {
							r.inboxIDs = append(r.inboxIDs, sid)
						}
					case 1:
						stepSeq++
						wid := fmt.Sprintf("iw-%d", stepSeq)
						if len(r.waitIDs) > 0 && rng.Chance(0.3) {
							wid = r.waitIDs[rng.IntN(len(r.waitIDs))]
						}
						w := statev2.InboxWait{ID: wid, Inbox: inbox}
						if rng.Chance(0.4) {
							w.ParallelCoalesceKey = "pck-rf"
						}
						if rng.Chance(0.4) {
							m := 1 + rng.IntN(2)
							w.Batch = &statev2.InboxBatch{Max: &m, Drain: rng.Chance(0.3), Unread: rng.Chance(0.3)}
						}
						rW, rErr := redisSvc.RecordInboxWait(ctx, r.id, w)
						eW, eErr := engSvc.RecordInboxWait(ctx, r.id, w)
						if !sameErr(rErr, eErr) || !reflect.DeepEqual(rW, eW) {
							t.Fatalf("seed=%d op=%d RecordInboxWait: redis=(%+v,%v) engine=(%+v,%v)", seed, op, rW, rErr, eW, eErr)
						}
						if rErr == nil {
							r.waitIDs = append(r.waitIDs, wid)
						}
					default:
						stepSeq++
						csid := fmt.Sprintf("ic-%d", stepSeq)
						rW, rHP, rErr := redisSvc.CloseInbox(ctx, r.id, statev2.InboxClose{StepID: csid, Inbox: inbox})
						eW, eHP, eErr := engSvc.CloseInbox(ctx, r.id, statev2.InboxClose{StepID: csid, Inbox: inbox})
						if !sameErr(rErr, eErr) || rHP != eHP || !reflect.DeepEqual(rW, eW) {
							t.Fatalf("seed=%d op=%d CloseInbox: redis=(%+v,%v,%v) engine=(%+v,%v,%v)", seed, op, rW, rHP, rErr, eW, eHP, eErr)
						}
					}

				case roll < 92:
					if len(claims) > 0 && rng.Chance(0.45) {
						idx := rng.IntN(len(claims))
						cp := claims[idx]
						if rErr, eErr := cp.r.Release(ctx), cp.e.Release(ctx); !sameErr(rErr, eErr) {
							t.Fatalf("seed=%d op=%d ReleaseClaim: redis=%v engine=%v", seed, op, rErr, eErr)
						}
						claims = append(claims[:idx], claims[idx+1:]...)
					} else {
						r := pool[rng.IntN(len(pool))]
						md := statev2.Metadata{ID: r.id, Config: statev2.Config{Idempotency: r.idemKey}}
						if rng.Chance(0.3) {
							md.ID.FunctionID = fn2
						}
						rC, _, rErr := statev2.TryClaimFinalization(ctx, redisSvc, md)
						eC, _, eErr := statev2.TryClaimFinalization(ctx, engSvc, md)
						if eErr != nil || !eC.Claimed() {
							t.Fatalf("seed=%d op=%d ClaimFinalization no-op engine=(%v,%v), want (true,nil)", seed, op, eC.Claimed(), eErr)
						}
						if rErr == nil && rC.Claimed() {
							claims = append(claims, claimPair{r: rC, e: eC})
						}
					}

				case roll < 96:
					r := pool[rng.IntN(len(pool))]
					if !r.live {
						continue
					}
					srcSt, err := engSvc.LoadState(ctx, r.id)
					if err != nil {
						t.Fatalf("LoadState for Migrate: %v", err)
					}
					srcStack, _ := engSvc.LoadStack(ctx, r.id)
					srcPend, _ := engSvc.LoadPending(ctx, r.id)
					srcDefs, _ := engSvc.LoadDefers(ctx, r.id)
					srcIW, _ := engSvc.LoadInboxWaits(ctx, r.id)
					srcIW.Answered = nil

					dstID := statev2.ID{
						RunID:      rng.NewULID(uint64(clock.NowMS())),
						FunctionID: r.id.FunctionID,
						Tenant:     r.id.Tenant,
					}
					dstMD := srcSt.Metadata
					dstMD.ID = dstID
					dstMD.Config.Idempotency = ""
					mig := statev2.MigrateState{
						Metadata:     dstMD,
						Events:       srcSt.Events,
						Steps:        srcSt.Steps,
						Stack:        srcStack,
						PendingSteps: srcPend,
						Defers:       srcDefs,
						InboxWaits:   srcIW,
					}
					if rErr, eErr := redisSvc.Migrate(ctx, mig), engSvc.Migrate(ctx, mig); !sameErr(rErr, eErr) {
						t.Fatalf("seed=%d op=%d Migrate: redis=%v engine=%v", seed, op, rErr, eErr)
					}
					migrated = append(migrated, &tracked{id: dstID, live: true})
					assertRunParity(op, "Migrate", dstID)

				default:
					r := pool[rng.IntN(len(pool))]
					if r.live && r.idemKey != "" {
						if ent, _ := engSvc.LookupIdempotency(ctx, r.id, r.idemKey); ent != nil && ent.RunID != r.id.RunID {
							continue
						}
					}
					if rErr, eErr := redisSvc.Delete(ctx, r.id), engSvc.Delete(ctx, r.id); !sameErr(rErr, eErr) {
						t.Fatalf("seed=%d op=%d Delete: redis=%v engine=%v", seed, op, rErr, eErr)
					}
					if r.live && r.idemKey != "" {
						// Wait briefly for async outbox tombstone delivery to the embedded IdemShard
						// so subsequent LookupIdempotency / Create sees parity with synchronous Redis.
						deadline := time.Now().Add(2 * time.Second)
						for time.Now().Before(deadline) {
							if ent, _ := engSvc.LookupIdempotency(ctx, r.id, r.idemKey); ent != nil && ent.IsTombstone {
								break
							}
							time.Sleep(time.Millisecond)
						}
					}
					r.live = false
					assertRunParity(op, "Delete", r.id)
				}

				if op%15 == 0 && len(pool) > 0 {
					r := pool[rng.IntN(len(pool))]
					assertRunParity(op, "periodic", r.id)
					if r.idemKey != "" {
						rI, rErr := redisSvc.LookupIdempotency(ctx, r.id, r.idemKey)
						eI, eErr := engSvc.LookupIdempotency(ctx, r.id, r.idemKey)
						if !sameErr(rErr, eErr) || !reflect.DeepEqual(rI, eI) {
							t.Fatalf("seed=%d op=%d LookupIdempotency(%q): redis=(%+v,%v) engine=(%+v,%v)",
								seed, op, r.idemKey, rI, rErr, eI, eErr)
						}
					}
				}
			}

			for _, r := range pool {
				_ = redisSvc.Delete(ctx, r.id)
				if err := engSvc.Delete(ctx, r.id); err != nil {
					t.Fatalf("cleanup Delete: %v", err)
				}
			}
			for _, r := range migrated {
				_ = redisSvc.Delete(ctx, r.id)
				if err := engSvc.Delete(ctx, r.id); err != nil {
					t.Fatalf("cleanup Delete migrated: %v", err)
				}
			}
			if err := sim.VerifyConservation(eng); err != nil {
				t.Fatalf("seed=%d VerifyConservation: %v", seed, err)
			}
		})
	}
}

func TestEmptyMailboxNameDoesNotWakeOnUntaggedStep(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC))
	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	svc := statestore.NewEngineService(eng)
	id := statev2.ID{
		RunID:      ulid.MustNew(uint64(clk.NowMS()), nil),
		FunctionID: uuid.New(),
		Tenant: statev2.Tenant{
			AppID:     uuid.New(),
			EnvID:     uuid.New(),
			AccountID: uuid.New(),
		},
	}

	_, err = svc.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{ID: id},
		Events:   []json.RawMessage{json.RawMessage(`{"name":"test/evt"}`)},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Save a tagged inbox message so ItemTags is non-empty, then a plain untagged step.
	if _, err := svc.SaveInboxMessage(ctx, id, statev2.InboxMessage{
		Inbox:  "x",
		StepID: "msg-1",
		Value:  []byte(`{"inngest/inbox":"x"}`),
	}); err != nil {
		t.Fatalf("SaveInboxMessage: %v", err)
	}
	if _, err := svc.SaveStep(ctx, id, "plain-step", []byte(`{"a":1}`)); err != nil {
		t.Fatalf("SaveStep: %v", err)
	}

	// Recording a wait with an empty inbox name must NOT wake on the untagged plain step.
	wake, err := svc.RecordInboxWait(ctx, id, statev2.InboxWait{
		ID:    "w-empty",
		Inbox: "",
	})
	if err != nil {
		t.Fatalf("RecordInboxWait(empty): %v", err)
	}
	if wake != nil {
		t.Fatalf("RecordInboxWait(Inbox:\"\") woke unexpectedly on plain step: %+v", wake)
	}

	// Also verify the bounded-batch (maxCount != nil) path does not match untagged steps.
	maxOne := 1
	wakeBatch, err := svc.RecordInboxWait(ctx, id, statev2.InboxWait{
		ID:    "w-empty-batch",
		Inbox: "",
		Batch: &statev2.InboxBatch{Max: &maxOne},
	})
	if err != nil {
		t.Fatalf("RecordInboxWait(empty batch): %v", err)
	}
	if wakeBatch != nil {
		t.Fatalf("RecordInboxWait(Inbox:\"\", batch) woke unexpectedly on plain step: %+v", wakeBatch)
	}
}
