package devserver

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/domain"
	"github.com/inngest/inngest/pkg/execution/loops"
	"github.com/inngest/inngest/pkg/execution/state/kv/kvredis"
	"github.com/inngest/inngest/pkg/experimental/statestore/adapters/kvstatestore"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
)

func TestLoopKV(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts StartOpts
	}{
		{"redis", StartOpts{}},
		{"memory", StartOpts{UseStatestore: true}},
		{"disk", StartOpts{UseStatestore: true, StatestoreDir: t.TempDir()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			var backend loops.InboxKV
			start := func() func() {
				t.Helper()
				app, _, _ := newTestRunStateApp(t, tc.opts, fx.Populate(&backend))
				return func() {
					stopCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
					defer cancel()
					require.NoError(t, app.Stop(stopCtx))
				}
			}
			stop := start()
			defer func() { stop() }()
			if tc.opts.UseStatestore {
				require.IsType(t, (*kvstatestore.Store)(nil), backend)
			} else {
				require.IsType(t, (*kvredis.Store)(nil), backend)
			}

			tenant := domain.NewTenant(uuid.New(), uuid.New())
			id := loops.NewScopedID(tenant, uuid.New(), "scope", "key")
			store := loops.NewStore(backend)
			base, err := store.Open(ctx, id)
			require.NoError(t, err)
			snap, err := store.Commit(ctx, loops.Commit{
				Base: base, RunID: ulid.Make(), State: json.RawMessage(`{"count":1}`),
			})
			require.NoError(t, err)

			inbox := loops.NewInboxStore(backend)
			in := loops.Inbox{Tenant: tenant, LoopID: snap.LoopID, Name: "updates"}
			ev := loops.InboxEvent{ID: ulid.Make(), Event: json.RawMessage(`{"name":"test/update"}`)}
			require.NoError(t, inbox.Push(ctx, in, ev))
			pauseID := uuid.New()
			require.NoError(t, inbox.AddSubscription(ctx, in, "test/update", "", pauseID))
			require.NoError(t, loops.NewIndex(backend).Upsert(ctx, tenant, loops.IndexEntry{
				LoopID: snap.LoopID, FunctionID: id.FunctionID, Scope: id.Scope, Key: id.Key,
				UpdatedAt: snap.UpdatedAt, ExpiresAt: snap.ExpiresAt,
			}))

			if tc.opts.StatestoreDir != "" {
				stop()
				stop = start()
			}

			params := apiParams{Clients: &redisClients{}, DualWrite: &dualWrite{}, LoopKV: backend}
			got, err := params.v2ServiceOptions().LoopStates.Load(ctx, id)
			require.NoError(t, err)
			require.Equal(t, snap.LoopID, got.LoopID)
			require.JSONEq(t, string(snap.State), string(got.State))
			inbox = loops.NewInboxStore(backend)
			events, err := inbox.Peek(ctx, in, 0)
			require.NoError(t, err)
			require.Equal(t, []loops.InboxEvent{ev}, events)
			subs, err := inbox.Subscriptions(ctx, tenant, snap.LoopID)
			require.NoError(t, err)
			require.Len(t, subs, 1)
			require.Equal(t, pauseID, subs[0].PauseID)
			entries, err := loops.NewIndex(backend).List(ctx, loops.ListFilter{Tenant: tenant, Scope: id.Scope})
			require.NoError(t, err)
			require.Len(t, entries, 1)
			require.Equal(t, snap.LoopID, entries[0].LoopID)
		})
	}
}
