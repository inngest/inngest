package executor

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/domain"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/execution/driver"
	"github.com/inngest/inngest/pkg/execution/loops"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/execution/state"
	"github.com/inngest/inngest/pkg/execution/state/kv/kvredis"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/inngest/inngest/pkg/util"
	"github.com/jonboulle/clockwork"
	"github.com/oklog/ulid/v2"
	"github.com/redis/rueidis"
	"github.com/stretchr/testify/require"
)

func newScopedLoopHarness(t *testing.T) (*loopHarness, loops.Index) {
	t.Helper()
	h := newLoopHarness(t)
	h.req.Function.Loop = &inngest.Loop{
		Kind:    "agent",
		Scope:   "event.data.user_id",
		Key:     loopTestKeyExpr,
		IdleTTL: consts.DefaultLoopIdleTTL,
	}
	rc, err := rueidis.NewClient(rueidis.ClientOption{
		InitAddress:  []string{h.mr.Addr()},
		DisableCache: true,
	})
	require.NoError(t, err)
	t.Cleanup(rc.Close)

	idx := loops.NewIndex(kvredis.New(rc, ""))
	h.e.loopIndex = idx
	h.e.fl = singletonRetryFunctionLoader{fn: &h.req.Function}
	return h, idx
}

func scopedEvent(h *loopHarness, scope, key string) event.TrackedEvent {
	evt := h.req.Events[0].(event.InternalEvent)
	id := ulid.Make()
	evt.ID = id
	evt.Event.ID = id.String()
	evt.Event.Data = map[string]any{
		"user_id": scope,
		"id":      key,
	}
	return evt
}

func TestLoopScopeIsolationAndIndexLifecycle(t *testing.T) {
	h, idx := newScopedLoopHarness(t)
	tenant := domain.NewTenant(h.req.AccountID, h.req.WorkspaceID)

	drv := &loopReturnDriver{echo: true}
	h.e.driverv1 = map[string]driver.DriverV1{drv.Name(): drv}

	// Two different users share the same key "pr-42".
	drv.ops = []*state.GeneratorOpcode{
		loopReturnOp(t, state.LoopReturn{
			State: json.RawMessage(`{"owner":"user-a","n":1}`),
			Card:  json.RawMessage(`{"status":"reviewing","pr":42}`),
		}),
	}
	reqA := h.req
	reqA.Events = []event.TrackedEvent{scopedEvent(h, "user-a", "pr-42")}
	runA, mdA, err := h.e.Schedule(h.ctx, reqA)
	require.NoError(t, err)
	require.NotNil(t, runA)
	require.Equal(t, util.XXHash("6:user-a:pr-42"), mdA.Config.Semaphores[0].EvaluatedKeyHash)
	_, err = h.execute(t, mdA.ID)
	require.NoError(t, err)
	require.Equal(t, "user-a", drv.seen.Scope)
	require.Equal(t, "pr-42", drv.seen.Key)
	require.Nil(t, drv.seen.Card)

	drv.ops = []*state.GeneratorOpcode{
		loopReturnOp(t, state.LoopReturn{
			State: json.RawMessage(`{"owner":"user-b","n":10}`),
			Card:  json.RawMessage(`{"status":"blocked","pr":42}`),
		}),
	}
	reqB := h.req
	reqB.Events = []event.TrackedEvent{scopedEvent(h, "user-b", "pr-42")}
	runB, mdB, err := h.e.Schedule(h.ctx, reqB)
	require.NoError(t, err)
	require.NotNil(t, runB)
	require.Equal(t, util.XXHash("6:user-b:pr-42"), mdB.Config.Semaphores[0].EvaluatedKeyHash)
	_, err = h.execute(t, mdB.ID)
	require.NoError(t, err)

	// Each scope sees only its own loop and card.
	listA, err := idx.List(h.ctx, loops.ListFilter{Tenant: tenant, Scope: "user-a"})
	require.NoError(t, err)
	require.Len(t, listA, 1)
	require.Equal(t, "pr-42", listA[0].Key)
	require.JSONEq(t, `{"status":"reviewing","pr":42}`, string(listA[0].Card))

	listB, err := idx.List(h.ctx, loops.ListFilter{Tenant: tenant, Scope: "user-b"})
	require.NoError(t, err)
	require.Len(t, listB, 1)
	require.Equal(t, "pr-42", listB[0].Key)
	require.JSONEq(t, `{"status":"blocked","pr":42}`, string(listB[0].Card))

	// Second run for user-a receives its committed state + card, and End removes it from the index.
	drv.ops = []*state.GeneratorOpcode{
		loopReturnOp(t, state.LoopReturn{
			State: json.RawMessage(`{"owner":"user-a","done":true}`),
			End:   true,
		}),
	}
	reqA2 := h.req
	reqA2.Events = []event.TrackedEvent{scopedEvent(h, "user-a", "pr-42")}
	_, mdA2, err := h.e.Schedule(h.ctx, reqA2)
	require.NoError(t, err)
	_, err = h.execute(t, mdA2.ID)
	require.NoError(t, err)
	require.JSONEq(t, `{"owner":"user-a","n":1}`, string(drv.seen.State))
	require.JSONEq(t, `{"status":"reviewing","pr":42}`, string(drv.seen.Card))

	// user-a's index is now empty; user-b's index is untouched.
	listA, err = idx.List(h.ctx, loops.ListFilter{Tenant: tenant, Scope: "user-a"})
	require.NoError(t, err)
	require.Empty(t, listA)

	listB, err = idx.List(h.ctx, loops.ListFilter{Tenant: tenant, Scope: "user-b"})
	require.NoError(t, err)
	require.Len(t, listB, 1)
}

func TestLoopScopeExpireRemovesIndexEntry(t *testing.T) {
	h, idx := newScopedLoopHarness(t)
	clock := clockwork.NewFakeClockAt(time.Now().UTC().Truncate(time.Second))
	h.e.clock = clock
	tenant := domain.NewTenant(h.req.AccountID, h.req.WorkspaceID)

	drv := &loopReturnDriver{
		echo: true,
		ops: []*state.GeneratorOpcode{
			loopReturnOp(t, state.LoopReturn{
				State: json.RawMessage(`{"n":1}`),
				Card:  json.RawMessage(`{"status":"idle"}`),
			}),
		},
	}
	h.e.driverv1 = map[string]driver.DriverV1{drv.Name(): drv}

	req := h.req
	req.Events = []event.TrackedEvent{scopedEvent(h, "user-a", "pr-1")}
	_, md, err := h.e.Schedule(h.ctx, req)
	require.NoError(t, err)
	_, err = h.execute(t, md.ID)
	require.NoError(t, err)

	list, err := idx.List(h.ctx, loops.ListFilter{Tenant: tenant, Scope: "user-a", Now: clock.Now()})
	require.NoError(t, err)
	require.Len(t, list, 1)
	loopID := list[0].LoopID

	// Advance past idle TTL and run the expiry handler.
	clock.Advance(consts.DefaultLoopIdleTTL + time.Hour)
	err = h.e.handleLoopExpire(h.ctx, queue.Item{
		Kind: queue.KindLoopExpire,
		Identifier: state.Identifier{
			AccountID:   h.req.AccountID,
			WorkspaceID: h.req.WorkspaceID,
			WorkflowID:  h.req.Function.ID,
		},
		Payload: queue.PayloadLoop{
			Scope:  "user-a",
			Key:    "pr-1",
			LoopID: loopID,
		},
	})
	require.NoError(t, err)

	// Index entry is removed even when queried with an earlier clock.
	list, err = idx.List(h.ctx, loops.ListFilter{Tenant: tenant, Scope: "user-a", Now: clock.Now().Add(-consts.DefaultLoopIdleTTL)})
	require.NoError(t, err)
	require.Empty(t, list)
}

func TestLoopCardSizeLimit(t *testing.T) {
	h, _ := newScopedLoopHarness(t)
	oversized := `{"pad":"` + strings.Repeat("x", consts.MaxLoopCardSize) + `"}`
	drv := &loopReturnDriver{
		echo: true,
		ops: []*state.GeneratorOpcode{
			loopReturnOp(t, state.LoopReturn{
				State: json.RawMessage(`{"n":1}`),
				Card:  json.RawMessage(oversized),
			}),
		},
	}
	h.e.driverv1 = map[string]driver.DriverV1{drv.Name(): drv}

	req := h.req
	req.Events = []event.TrackedEvent{scopedEvent(h, "user-a", "pr-1")}
	_, md, err := h.e.Schedule(h.ctx, req)
	require.NoError(t, err)

	resp, err := h.execute(t, md.ID)
	h.requireLoopFailed(t, md.ID, resp, err, "loop card is")

	// State was not committed (counter stays at 0).
	id := loops.NewScopedID(domain.NewTenant(h.req.AccountID, h.req.WorkspaceID), h.req.Function.ID, "user-a", "pr-1")
	snap, err := h.store.Load(h.ctx, id)
	require.NoError(t, err)
	require.Equal(t, int64(0), snap.Counter)
}

type fullScopeIndex struct{}

func (fullScopeIndex) Upsert(context.Context, domain.Tenant, loops.IndexEntry) error {
	return loops.ErrScopeIndexFull
}
func (fullScopeIndex) Delete(context.Context, domain.Tenant, string, ulid.ULID) error { return nil }
func (fullScopeIndex) List(context.Context, loops.ListFilter) ([]loops.IndexEntry, error) {
	return nil, nil
}

func TestLoopScopeIndexFullRollsBackOpen(t *testing.T) {
	h, _ := newScopedLoopHarness(t)
	h.e.loopIndex = fullScopeIndex{}
	drv := &loopReturnDriver{
		echo: true,
		ops: []*state.GeneratorOpcode{
			loopReturnOp(t, state.LoopReturn{
				State: json.RawMessage(`{"n":1}`),
			}),
		},
	}
	h.e.driverv1 = map[string]driver.DriverV1{drv.Name(): drv}

	id := loops.NewScopedID(domain.NewTenant(h.req.AccountID, h.req.WorkspaceID), h.req.Function.ID, "user-a", "pr-1")

	// First trigger fails without retry with ErrScopeIndexFull and rolls back the opened record.
	req1 := h.req
	req1.Events = []event.TrackedEvent{scopedEvent(h, "user-a", "pr-1")}
	_, md1, err := h.e.Schedule(h.ctx, req1)
	require.NoError(t, err)
	_, err = h.execute(t, md1.ID)
	require.Error(t, err)
	require.False(t, queue.ShouldRetry(err, 0, 3))
	require.Contains(t, err.Error(), "active instance limit")
	require.Equal(t, 0, drv.calls)

	_, err = h.store.Load(h.ctx, id)
	require.ErrorIs(t, err, loops.ErrNotFound)

	// A second trigger for the same (scope, key) must not bypass the limit.
	req2 := h.req
	req2.Events = []event.TrackedEvent{scopedEvent(h, "user-a", "pr-1")}
	_, md2, err := h.e.Schedule(h.ctx, req2)
	require.NoError(t, err)
	_, err = h.execute(t, md2.ID)
	require.Error(t, err)
	require.False(t, queue.ShouldRetry(err, 0, 3))
	require.Contains(t, err.Error(), "active instance limit")
	require.Equal(t, 0, drv.calls)
}

func TestLoopSemaphoreKeyDelimiterSafety(t *testing.T) {
	h, _ := newScopedLoopHarness(t)

	req1 := h.req
	req1.Events = []event.TrackedEvent{scopedEvent(h, "a", "b\x00c")}
	_, md1, err := h.e.Schedule(h.ctx, req1)
	require.NoError(t, err)

	req2 := h.req
	req2.Events = []event.TrackedEvent{scopedEvent(h, "a\x00b", "c")}
	_, md2, err := h.e.Schedule(h.ctx, req2)
	require.NoError(t, err)

	require.NotEqual(t, md1.Config.Semaphores[0].EvaluatedKeyHash, md2.Config.Semaphores[0].EvaluatedKeyHash)
}

func TestLoopScopeIndexFullRollsBackUncommittedRecord(t *testing.T) {
	h, _ := newScopedLoopHarness(t)
	h.e.loopIndex = fullScopeIndex{}
	drv := &loopReturnDriver{
		echo: true,
		ops:  []*state.GeneratorOpcode{loopReturnOp(t, state.LoopReturn{State: json.RawMessage(`{"n":1}`)})},
	}
	h.e.driverv1 = map[string]driver.DriverV1{drv.Name(): drv}

	// A record left by a run that died between Open and admission.
	id := loops.NewScopedID(domain.NewTenant(h.req.AccountID, h.req.WorkspaceID), h.req.Function.ID, "user-a", "pr-1")
	_, err := h.store.Open(h.ctx, id)
	require.NoError(t, err)

	req := h.req
	req.Events = []event.TrackedEvent{scopedEvent(h, "user-a", "pr-1")}
	_, md, err := h.e.Schedule(h.ctx, req)
	require.NoError(t, err)
	_, err = h.execute(t, md.ID)
	require.Error(t, err)
	require.False(t, queue.ShouldRetry(err, 0, 3))
	require.Contains(t, err.Error(), "active instance limit")
	require.Equal(t, 0, drv.calls)

	_, err = h.store.Load(h.ctx, id)
	require.ErrorIs(t, err, loops.ErrNotFound)
}

func TestLoopScopeAdmitsUncommittedRecord(t *testing.T) {
	h, idx := newScopedLoopHarness(t)
	tenant := domain.NewTenant(h.req.AccountID, h.req.WorkspaceID)
	// The SDK returns without committing, so only admission can write the entry.
	drv := &loopReturnDriver{echo: true}
	h.e.driverv1 = map[string]driver.DriverV1{drv.Name(): drv}

	id := loops.NewScopedID(tenant, h.req.Function.ID, "user-a", "pr-1")
	_, err := h.store.Open(h.ctx, id)
	require.NoError(t, err)

	req := h.req
	req.Events = []event.TrackedEvent{scopedEvent(h, "user-a", "pr-1")}
	_, md, err := h.e.Schedule(h.ctx, req)
	require.NoError(t, err)
	_, _ = h.execute(t, md.ID)

	list, err := idx.List(h.ctx, loops.ListFilter{Tenant: tenant, Scope: "user-a"})
	require.NoError(t, err)
	require.Len(t, list, 1)
}

func TestLoopScopeIndexOutlivesInFlightRun(t *testing.T) {
	h, idx := newScopedLoopHarness(t)
	tenant := domain.NewTenant(h.req.AccountID, h.req.WorkspaceID)
	drv := &loopReturnDriver{
		echo: true,
		ops:  []*state.GeneratorOpcode{loopReturnOp(t, state.LoopReturn{State: json.RawMessage(`{"n":1}`)})},
	}
	h.e.driverv1 = map[string]driver.DriverV1{drv.Name(): drv}

	req := h.req
	req.Events = []event.TrackedEvent{scopedEvent(h, "user-a", "pr-1")}
	_, md, err := h.e.Schedule(h.ctx, req)
	require.NoError(t, err)
	_, err = h.execute(t, md.ID)
	require.NoError(t, err)

	id := loops.NewScopedID(tenant, h.req.Function.ID, "user-a", "pr-1")
	snap, err := h.store.Load(h.ctx, id)
	require.NoError(t, err)

	// Between the stored expiry and the grace the entry is still listed, so a
	// run that Touch extended past the idle TTL stays visible.
	list, err := idx.List(h.ctx, loops.ListFilter{Tenant: tenant, Scope: "user-a", Now: snap.ExpiresAt.Add(time.Minute)})
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.WithinDuration(t, snap.ExpiresAt.Add(consts.MaxFunctionTimeout), list[0].ExpiresAt, time.Millisecond)

	list, err = idx.List(h.ctx, loops.ListFilter{Tenant: tenant, Scope: "user-a", Now: snap.ExpiresAt.Add(consts.MaxFunctionTimeout)})
	require.NoError(t, err)
	require.Empty(t, list)
}
